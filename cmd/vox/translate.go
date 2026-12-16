package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 代译实例不挂到通用 HTTP 网关，不使用会记录上游错误详情的 logHooks。
func loadTranslation(path string, s *captiongw.Server, log *slog.Logger) (*captiongw.Translator, *engine.Engine, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var cfg struct {
		Profiles map[string]engine.Profile   `json:"profiles"`
		Policy   captiongw.TranslationPolicy `json:"policy"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF {
		return nil, nil, errors.New("代译配置格式错误，请检查 profiles 和 policy")
	}
	e := engine.New(nil)
	ten, err := e.AddTenant(engine.TenantConfig{ID: "translation", Profiles: cfg.Profiles, MaxSessions: cfg.Policy.MaxConcurrent})
	if err != nil {
		e.Shutdown(context.Background())
		return nil, nil, errors.New("无法加载代译模型，请检查模型配置和服务方密钥")
	}
	translator, err := captiongw.NewTranslator(s, ten, cfg.Policy, func(u captiongw.TranslationUsage) {
		args := []any{"profile", u.Profile, "payment", u.Payment, "audio_seconds", u.AudioSeconds, "reported", u.UsageReported, "usage", usageJSON(u.Usage)}
		if u.Elapsed.First.Known() {
			args = append(args, "model_first", u.Elapsed.First.Duration)
		}
		if u.Elapsed.Final.Known() {
			args = append(args, "model_final", u.Elapsed.Final.Duration)
		}
		log.Info("translation", args...)
	})
	if err != nil {
		e.Shutdown(context.Background())
		return nil, nil, err
	}
	return translator, e, nil
}

// WebSocket 上的节点签名验证身份，传输保密依靠 TLS。只给本机测试允许明文。
func collaborationURL(raw string) error {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" {
		if u.Scheme == "wss" || (u.Scheme == "ws" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())) {
			return nil
		}
	}
	return errors.New("协作连接需要 wss:// 地址，ws:// 只用于本机回环，地址中不能附带凭据")
}

func cmdTranslate(args []string) (result error) {
	fs := flag.NewFlagSet("vox translate", flag.ContinueOnError)
	ip := identityFlag(fs)
	plan := planOptions(fs)
	sessionFile := fs.String("session-file", "", "多人协商凭证，与 -plan-file 分开使用")
	waitFor := fs.Int("wait-for", 1, "多人代译开始前等待的接收者确认数")
	address := fs.String("url", "", "代译服务地址 wss://…/v1/node")
	tokenFile := fs.String("token-file", "", "签发给发声方的 translate 凭证文件")
	allow := fs.Bool("send-voice", false, "允许发送标准输入的单声道 PCM16 小端原声")
	rate := fs.Int("rate", 16000, "输入采样率，必须匹配代译模型")
	pay := fs.String("pay", "", "确认使用 service 或 delegated 额度")
	model := fs.String("model", "", "确认使用的服务端模型名")
	cfg := fs.String("config", "", "仅 delegated，本机签发短期令牌用的租户配置")
	tenant := fs.String("tenant", "local", "仅 delegated，配置中的租户")
	profile := fs.String("profile", "", "仅 delegated，本机用来签令牌的模型")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || !*allow || *tokenFile == "" || *model == "" || *pay == "" || *rate <= 0 {
		return errors.New("用法：vox translate -url 地址 -token-file 文件 -model 名称 -pay service|delegated -send-voice < 录音.pcm")
	}
	if err := collaborationURL(*address); err != nil {
		return err
	}
	raw, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	o := node.DialOptions{Identity: id, Token: strings.TrimSpace(string(raw))}
	var tr captiongw.Translation
	var p flowgw.Permit
	if *sessionFile != "" {
		if plan.file != "" || plan.track != "" {
			return errors.New("-session-file 使用 flow 凭证指定的来源，不能再指定 -plan-file 或 -track")
		}
		p, err = flowgw.Authorized(o)
		if err != nil {
			return err
		}
		if p.Process == nil || p.Topic.Source.Origin != id.ID() {
			return stream.ErrForbidden
		}
		tr.Profile, tr.Payment = p.Process.Model, p.Process.Payment
	} else {
		if *waitFor != 1 {
			return errors.New("-wait-for 仅用于多人代译")
		}
		tr, err = captiongw.AuthorizedTranslation(o)
		if err != nil {
			return err
		}
	}
	if tr.Profile != *model || string(tr.Payment) != *pay {
		return errors.New("凭证的模型或额度与本机同意的范围不符")
	}
	opt := captiongw.TranslationOptions{Expected: tr, AllowVoice: *allow}
	if tr.Payment == routing.Delegated {
		if *cfg == "" || *profile == "" {
			return errors.New("用户额度需要本机 -config 和 -profile")
		}
		configs, _, err := loadConfig(*cfg)
		if err != nil {
			return errors.New("本机租户配置读取失败")
		}
		e := engine.New(nil)
		defer e.Shutdown(context.Background())
		for _, tc := range configs {
			if tc.ID == *tenant {
				opt.Tenant, err = e.AddTenant(tc)
				if err != nil {
					return errors.New("无法加载本机授权模型")
				}
				break
			}
		}
		if opt.Tenant == nil {
			return errors.New("没有找到本机授权租户")
		}
		opt.Profile = *profile
	} else if *cfg != "" || *profile != "" {
		return errors.New("服务方额度不需要本机模型配置")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *sessionFile != "" {
		options := flowOptions{permit: p, data: o, url: *address, sessionFile: *sessionFile, waitFor: *waitFor}
		return options.run(ctx, func(ctx context.Context, c stream.Conn) error {
			link, err := captiongw.OpenFlowTranslation(ctx, c, o, captiongw.FlowOptions{Expected: p, AllowVoice: *allow, Tenant: opt.Tenant, Profile: opt.Profile})
			if err != nil {
				return err
			}
			return uploadTranslation(ctx, link, *rate)
		})
	}
	if plan.file != "" {
		agreement, err := plan.start(ctx, *address, o, tr.Route, routing.Voice)
		if err != nil {
			return err
		}
		defer finishPlan(agreement, &result)
		ctx = agreement.Context()
	} else if plan.track != "" {
		return errors.New("-track 仅与 -plan-file 同时使用")
	}
	conn, err := streamws.Dial(ctx, *address)
	if err != nil {
		return err
	}
	link, err := captiongw.OpenTranslation(ctx, conn, o, opt)
	if err != nil {
		return err
	}
	return uploadTranslation(ctx, link, *rate)
}

func uploadTranslation(ctx context.Context, link *captiongw.TranslationLink, rate int) error {
	defer link.Close()
	if link.AudioIn().Rate != rate {
		return fmt.Errorf("此模型需要 %d Hz 单声道 PCM16", link.AudioIn().Rate)
	}
	fmt.Fprintln(os.Stderr, "已连接代译服务，等待原声")
	sent, done := make(chan error, 1), make(chan error, 1)
	go func() { sent <- sendPCM(ctx, os.Stdin, link) }()
	go func() { _, err := link.Wait(ctx); done <- err }()
	select {
	case err := <-done:
		return err
	case err := <-sent:
		if err != nil {
			return err
		}
	}
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		return errors.New("等待代译定稿超时")
	}
}

func sendPCM(ctx context.Context, in io.Reader, link *captiongw.TranslationLink) error {
	buf := make([]byte, max(2, link.AudioIn().Rate/25*2))
	anyAudio := false
	for {
		n, err := io.ReadFull(in, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n%2 != 0 {
			return errors.New("录音末尾不足一个 PCM16 采样")
		}
		if n > 0 {
			if !anyAudio && n >= 12 && string(buf[:4]) == "RIFF" && string(buf[8:12]) == "WAVE" {
				return errors.New("请传入无文件头的 PCM16 数据")
			}
			if e := link.Send(ctx, buf[:n]); e != nil {
				return e
			}
			anyAudio = true
		}
		if err != nil {
			break
		}
	}
	if !anyAudio {
		return errors.New("没有输入原声")
	}
	return link.End(ctx)
}
