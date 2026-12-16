package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// 配对的节点之间「起点说话、终点看字」（gateway/peergw），两台机器上各跑一边：
//
//	终点 A：      vox token issue -rights talk -holder <B 的 ID>      签一张凭证交给 B
//	             vox -addr 0.0.0.0:8787 -node -peer-lang zh          字幕打在日志里
//	起点 B：      vox speak -url ws://A:8787/v1/node -token-file a.token -profile livetranslate -in voice.pcm
//
// 模型由 B 自己调，只把文字发给 A，A 收不到 B 的语音和密钥。A 不代调（授权代调只属于服务器，见 vox translate）。
// 不给 -in 时从标准输入逐行读文字当文本帧送，配 echo 模型试协议。

// removedFlag 让节点之间代调用过的旧参数报出原因，不当成没见过的参数，也不悄悄忽略。
func removedFlag(fs *flag.FlagSet, name string, isBool bool) {
	add := fs.Func
	if isBool {
		add = fs.BoolFunc
	}
	add(name, "已移除，给了就报错：节点之间不代调模型", func(string) error {
		return errors.New("这个参数已移除：节点之间不代调模型，说话的一方用自己的模型；授权代调只属于服务器，见 vox translate")
	})
}

func cmdSpeak(args []string) error {
	fs := flag.NewFlagSet("vox speak", flag.ContinueOnError)
	ip := identityFlag(fs)
	url := fs.String("url", "", "对方的节点入口 ws(s)://…/v1/node（直连）")
	rdv := fs.String("rendezvous", "", "经常开节点牵线：常开节点的 ws(s)://…/v1/node/signal（和 -url 二选一）")
	sigTok := fs.String("signal-token-file", "", "常开节点主人签给本机的牵线凭证文件（-rendezvous 时要）")
	tokFile := fs.String("token-file", "", "对方签给本机的 talk 凭证文件（对方 vox token issue -rights talk 打印的）")
	cfgPath := fs.String("config", "", "租户配置 JSON（同 vox -config）；不给用内置的 local")
	tenant := fs.String("tenant", "local", "用哪个租户的模型")
	profile := fs.String("profile", "", "本机自己调的模型（必填）")
	source := fs.String("source", "", "你说的语种；空 = 自动识别")
	removedFlag(fs, "text", true)
	removedFlag(fs, "force", false)
	in := fs.String("in", "", "要送的音频：原始 PCM16（格式按日志里的 audio_in），- 为标准输入；不给 = 从标准输入逐行读文字")
	var ice []string
	fs.Func("ice-server", "点对点用的 STUN 服务器 URL（可重复）", func(v string) error {
		ice = append(ice, v)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*url == "") == (*rdv == "") {
		return errors.New("-url 和 -rendezvous 必须且只能给一个")
	}
	if *profile == "" {
		return errors.New("-profile 必填：节点之间不代调，用本机自己的模型")
	}
	tb, err := os.ReadFile(*tokFile)
	if err != nil {
		return fmt.Errorf("-token-file：%w", err)
	}
	token := strings.TrimSpace(string(tb))
	tok, err := stream.ParseToken(token)
	if err != nil {
		return fmt.Errorf("-token-file：%w", err)
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	tenants, _, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	eng := engine.New(logHooks{log: log})
	defer eng.Shutdown(context.Background())
	for _, tc := range tenants {
		if _, err := eng.AddTenant(tc); err != nil {
			return err
		}
	}
	ten, ok := eng.Tenant(*tenant)
	if !ok {
		return fmt.Errorf("没有租户 %q", *tenant)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var conn stream.Conn
	if *url != "" {
		conn, err = streamws.Dial(ctx, *url)
	} else {
		var sb []byte
		if sb, err = os.ReadFile(*sigTok); err != nil {
			return fmt.Errorf("-signal-token-file：%w", err)
		}
		var rtc streamrtc.Config
		for _, u := range ice {
			rtc.ICEServers = append(rtc.ICEServers, webrtc.ICEServer{URLs: []string{u}})
		}
		conn, err = peergw.DialRendezvous(ctx, *rdv, strings.TrimSpace(string(sb)), id, stream.EncodeID(tok.Addr().Owner), rtc)
	}
	if err != nil {
		return err
	}
	s, err := peergw.Speak(ctx, conn, peergw.SpeakOptions{
		Identity: id, Token: token, Tenant: ten, Profile: *profile, Source: *source,
	})
	if err != nil {
		return err
	}
	log.Info("peer talk", "viewer", s.Viewer, "audio_in", audioJSON(s.AudioIn))

	go func() {
		var err error
		if *in != "" {
			err = sendAudio(ctx, s, *in)
		} else {
			err = sendLines(ctx, s, os.Stdin)
		}
		if err != nil && ctx.Err() == nil {
			log.Error("send", "err", err)
		}
		_ = s.End(context.WithoutCancel(ctx))
	}()
	for f := range s.Frames() {
		if line, ok := captionLine(f); ok {
			fmt.Println(line)
		}
	}
	usage, err := s.Result()
	if usage != nil {
		log.Info("peer talk usage", "usage", usageJSON(*usage))
	}
	return err
}

func audioJSON(a *contract.AudioFormat) string {
	if a == nil {
		return "未声明"
	}
	b, _ := json.Marshal(a)
	return string(b)
}

// sendAudio 按实时速度送原始 PCM16，每 20 ms 一帧。
func sendAudio(ctx context.Context, s *peergw.Speaker, path string) error {
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
	}
	rate, ch := 16000, 1
	if a := s.AudioIn; a != nil {
		if a.Codec != contract.CodecPCM16 {
			return fmt.Errorf("模型要的音频是 %s，-in 只支持原始 PCM16", a.Codec)
		}
		rate, ch = a.Rate, a.Channels
	}
	buf := make([]byte, rate*ch*2/50)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			f := contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: append([]byte(nil), buf[:n]...)}
			if serr := s.Send(ctx, f); serr != nil {
				return serr
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// sendLines 逐行送文本帧（配 echo 试协议）。
func sendLines(ctx context.Context, s *peergw.Speaker, r io.Reader) error {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if err := s.Send(ctx, contract.Text(sc.Text())); err != nil {
			return err
		}
	}
	return sc.Err()
}

// captionLine 把一帧文字变成一行给人看：字幕只打定稿的那条，普通文本原样打。
func captionLine(f contract.Frame) (string, bool) {
	if f.Kind != contract.KindText {
		return "", false
	}
	if f.Codec == contract.CodecCaption {
		var c contract.Caption
		if json.Unmarshal(f.Data, &c) != nil || !c.Final {
			return "", false
		}
		return "[" + c.Role + "] " + c.Text, true
	}
	return string(f.Data), true
}
