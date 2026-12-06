// Command voxprobe 是手工冒烟工具：对着运行中的 vox 跑 echo 回环，打印收发统计。
//
//	voxprobe -addr 127.0.0.1:8080 ws    # WebSocket 拥有者 + 一个旁听者
//	voxprobe -addr 127.0.0.1:8080 rtc   # WebRTC：RTP 音频 + DataChannel 文本
//
// 令牌从 -token-file 读（缺省和 vox 一样是 ~/.config/vox/token）。每个请求都带 X-Vox-Protocol 头，
// 声明按本仓库的自家协议版本写（gateway.ProtocolVersion）；服务端版本对不上时请求回 400，探针直接失败。
//
// ws 的音频载荷是任意字节、标成 opus——WebSocket 入口不解码，正好验证它确实原样透传。
// rtc 发真的 Opus（1 kHz 正弦）：WebRTC 网关在边界上转码，回来的音频解码后检查正弦的幅度和信噪比。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/media/opus"
)

const nAudio = 100

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "vox 地址")
	tokenFile := flag.String("token-file", "", "vox 的令牌文件；缺省 $XDG_CONFIG_HOME/vox/token")
	flag.Parse()
	if err := useToken(*tokenFile); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var err error
	switch flag.Arg(0) {
	case "ws":
		err = probeWS(ctx, *addr)
	case "rtc":
		err = probeRTC(ctx, *addr)
	default:
		err = fmt.Errorf("usage: voxprobe [-addr host:port] ws|rtc")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	if n, err := liveSessions(*addr); err == nil {
		fmt.Printf("server live sessions after probe: %d\n", n)
	}
}

// useToken 让 http.DefaultClient 的每个请求都带上令牌。websocket.Dial 没指定 HTTPClient 时
// 也用它，所以 HTTP、WebSocket、WebRTC 信令一处就都覆盖了。
func useToken(path string) error {
	if path == "" {
		p, err := gateway.DefaultTokenPath()
		if err != nil {
			return err
		}
		path = p
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	http.DefaultClient.Transport = bearer{token: strings.TrimSpace(string(b)), next: http.DefaultTransport}
	return nil
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context()) // RoundTripper 不该改调用方的请求
	r.Header.Set("Authorization", "Bearer "+b.token)
	r.Header.Set(gateway.ProtocolHeader, gateway.ProtocolVersion)
	return b.next.RoundTrip(r)
}

func payload(i int) []byte { return fmt.Appendf(nil, "opus-%03d", i) }

// tally 统计收到的帧，并检查音频是否按序、原样回来。
type tally struct {
	mu               sync.Mutex
	audio, text, ctl int
	audioInOrder     bool
	texts, controls  []string
	firstBad         string
}

func newTally() *tally { return &tally{audioInOrder: true} }

func (t *tally) add(f contract.Frame) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch f.Kind {
	case contract.KindAudio:
		if !bytes.Equal(f.Data, payload(t.audio)) && t.audioInOrder {
			t.audioInOrder = false
			t.firstBad = fmt.Sprintf("audio #%d seq=%d data=%q", t.audio, f.Seq, f.Data)
		}
		t.audio++
	case contract.KindText:
		t.text++
		t.texts = append(t.texts, string(f.Data))
	case contract.KindControl:
		t.ctl++
		t.controls = append(t.controls, f.Codec)
	}
}

func (t *tally) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := fmt.Sprintf("audio=%d (in order & identical: %v) text=%d %q control=%d %q", t.audio, t.audioInOrder, t.text, t.texts, t.ctl, t.controls)
	if t.firstBad != "" {
		s += " first mismatch: " + t.firstBad
	}
	return s
}

// ---------- WebSocket ----------

func probeWS(ctx context.Context, addr string) error {
	owner, resp, err := websocket.Dial(ctx, "ws://"+addr+"/v1/ws?profile=echo&mode=duplex", nil)
	if err != nil {
		return err
	}
	defer owner.CloseNow()
	fmt.Printf("server vox protocol: %s\n", resp.Header.Get(gateway.ProtocolHeader))
	id, err := readSessionID(ctx, owner)
	if err != nil {
		return err
	}
	fmt.Println("ws owner session:", id)

	listener, _, err := websocket.Dial(ctx, "ws://"+addr+"/v1/ws?attach="+id, nil)
	if err != nil {
		return err
	}
	defer listener.CloseNow()
	if _, err := readSessionID(ctx, listener); err != nil { // 收到 session 帧 = 已订阅
		return err
	}

	ownerT, listenT := newTally(), newTally()
	var wg sync.WaitGroup
	for _, x := range []struct {
		c *websocket.Conn
		t *tally
	}{{owner, ownerT}, {listener, listenT}} {
		wg.Go(func() { readWS(ctx, x.c, x.t) })
	}

	// 按真实节奏每 20ms 发一帧。不节流地狂发会触发 Realtime 队列丢旧帧（这是设计行为，
	// 接收端能从 Seq 跳号看到），那样就验证不了"原样回环"了。
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for i := range nAudio {
		<-tick.C
		f := contract.Frame{Kind: contract.KindAudio, Seq: uint64(i), TS: int64(i) * 20000, Codec: contract.CodecOpus, Data: payload(i)}
		if err := owner.Write(ctx, websocket.MessageBinary, gateway.EncodeBinary(f)); err != nil {
			return err
		}
	}
	for i, s := range []string{"你好", "hello", "第三句"} {
		f := contract.Text(s)
		f.Seq = uint64(i)
		if err := writeJSON(ctx, owner, f); err != nil {
			return err
		}
	}
	if err := writeJSON(ctx, owner, contract.Control(contract.CtlInterrupt, nil)); err != nil {
		return err
	}
	if err := writeJSON(ctx, owner, contract.Control(gateway.CtlEnd, nil)); err != nil {
		return err
	}
	wg.Wait() // 输入结束 → echo 返回 → 会话结束 → 服务端关闭两条连接
	fmt.Println("ws owner   :", ownerT)
	fmt.Println("ws listener:", listenT)
	return nil
}

func readSessionID(ctx context.Context, c *websocket.Conn) (string, error) {
	_, b, err := c.Read(ctx)
	if err != nil {
		return "", err
	}
	var j gateway.JSONFrame
	if err := json.Unmarshal(b, &j); err != nil || j.Codec != gateway.CtlSession {
		return "", fmt.Errorf("expected session frame, got %s", b)
	}
	return j.Text, nil
}

func readWS(ctx context.Context, c *websocket.Conn, t *tally) {
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var f contract.Frame
		if typ == websocket.MessageBinary {
			f, err = gateway.DecodeBinary(b)
		} else {
			var j gateway.JSONFrame
			if err = json.Unmarshal(b, &j); err == nil {
				f, err = j.Frame()
			}
		}
		if err == nil {
			t.add(f)
		}
	}
}

func writeJSON(ctx context.Context, c *websocket.Conn, f contract.Frame) error {
	b, _ := json.Marshal(gateway.ToJSON(f))
	return c.Write(ctx, websocket.MessageText, b)
}

// ---------- WebRTC ----------

const (
	rtcRate   = 48000
	rtcFrame  = rtcRate / 50 // 20 ms
	probeTone = 1000.0
)

// rtcAudio 收集网关发回的 Opus 包。
type rtcAudio struct {
	mu    sync.Mutex
	pkts  [][]byte
	gaps  int
	last  uint16
	begun bool
}

func (a *rtcAudio) add(seq uint16, payload []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun && seq != a.last+1 {
		a.gaps++
	}
	a.last, a.begun = seq, true
	a.pkts = append(a.pkts, payload)
}

// report 解码收到的音频，用最小二乘拟合 1 kHz 正弦，返回包数、幅度和信噪比。
func (a *rtcAudio) report() (string, error) {
	a.mu.Lock()
	pkts := append([][]byte(nil), a.pkts...)
	gaps := a.gaps
	a.mu.Unlock()
	if len(pkts) < nAudio*9/10 {
		return "", fmt.Errorf("只收回 %d/%d 个音频包", len(pkts), nAudio)
	}
	dec, err := opus.NewDecoder(rtcRate, 1)
	if err != nil {
		return "", err
	}
	defer dec.Close()
	var pcm []int16
	buf := make([]int16, rtcRate*120/1000)
	for _, p := range pkts {
		if n, err := dec.Decode(p, buf); err == nil {
			pcm = append(pcm, buf[:n]...)
		}
	}
	steady := pcm[len(pcm)/5 : len(pcm)*4/5] // 去掉起止的过渡
	var ss, cc, sc, xs, xc float64
	for i, v := range steady {
		w := 2 * math.Pi * probeTone * float64(i) / rtcRate
		s, c := math.Sin(w), math.Cos(w)
		ss, cc, sc = ss+s*s, cc+c*c, sc+s*c
		xs, xc = xs+float64(v)*s, xc+float64(v)*c
	}
	det := ss*cc - sc*sc
	ca, cb := (xs*cc-xc*sc)/det, (xc*ss-xs*sc)/det
	var sig, res float64
	for i, v := range steady {
		w := 2 * math.Pi * probeTone * float64(i) / rtcRate
		y := ca*math.Sin(w) + cb*math.Cos(w)
		sig, res = sig+y*y, res+(float64(v)-y)*(float64(v)-y)
	}
	snr := 10 * math.Log10(sig/res)
	out := fmt.Sprintf("audio packets=%d rtp seq gaps=%d, 1 kHz tone amplitude=%.0f (sent 10000) SNR=%.1f dB", len(pkts), gaps, math.Hypot(ca, cb), snr)
	if snr < 15 {
		return out, fmt.Errorf("回来的音频不像送出去的正弦：%s", out)
	}
	return out, nil
}

func probeRTC(ctx context.Context, addr string) error {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return err
	}
	defer pc.Close()

	// 没编进 libopus 时只测 DataChannel（网关对带音频的 offer 会回 501）。
	var track *webrtc.TrackLocalStaticSample
	var enc *opus.Encoder
	if opus.Available {
		if enc, err = opus.NewEncoder(rtcRate, 1, opus.AppVoIP); err != nil {
			return err
		}
		defer enc.Close()
		track, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: rtcRate, Channels: 2}, "mic", "probe")
		if err != nil {
			return err
		}
		if _, err := pc.AddTrack(track); err != nil {
			return err
		}
	} else {
		fmt.Println("rtc: 本构建没有 libopus，只测 DataChannel")
	}
	dc, err := pc.CreateDataChannel("control", nil)
	if err != nil {
		return err
	}

	t := newTally()
	audio := &rtcAudio{}
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			audio.add(pkt.SequenceNumber, pkt.Payload)
		}
	})
	dcOpen := make(chan struct{})
	dc.OnOpen(func() { close(dcOpen) })
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var j gateway.JSONFrame
		if json.Unmarshal(m.Data, &j) == nil {
			if f, err := j.Frame(); err == nil {
				t.add(f)
			}
		}
	})
	connected := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}
	<-gathered
	body, _ := json.Marshal(pc.LocalDescription())
	resp, err := http.Post("http://"+addr+"/v1/rtc/offer?profile=echo", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("offer: HTTP %d: %s", resp.StatusCode, b)
	}
	fmt.Println("rtc session:", resp.Header.Get("X-Vox-Session"))
	var answer webrtc.SessionDescription
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return err
	}
	if err := pc.SetRemoteDescription(answer); err != nil {
		return err
	}

	for _, ch := range []chan struct{}{connected, dcOpen} {
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("connect: %w (state=%s)", ctx.Err(), pc.ConnectionState())
		}
	}
	fmt.Println("rtc connected, data channel open")

	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	frame := make([]int16, rtcFrame)
	pkt := make([]byte, opus.MaxPacket)
	for i := range nAudio {
		<-tick.C
		if track != nil {
			for j := range frame {
				frame[j] = int16(10000 * math.Sin(2*math.Pi*probeTone*float64(i*rtcFrame+j)/rtcRate))
			}
			n, err := enc.Encode(frame, pkt)
			if err != nil {
				return err
			}
			if err := track.WriteSample(media.Sample{Data: pkt[:n], Duration: 20 * time.Millisecond}); err != nil {
				return err
			}
		}
		if i == nAudio/2 {
			for _, s := range []string{"你好", "hello"} {
				b, _ := json.Marshal(gateway.ToJSON(contract.Text(s)))
				if err := dc.SendText(string(b)); err != nil {
					return err
				}
			}
			b, _ := json.Marshal(gateway.ToJSON(contract.Control(contract.CtlInterrupt, nil)))
			_ = dc.SendText(string(b))
		}
	}
	time.Sleep(500 * time.Millisecond) // 等最后几帧回来
	fmt.Println("rtc recv:", t)
	var aerr error
	if track != nil {
		var rep string
		rep, aerr = audio.report()
		fmt.Println("rtc audio:", rep)
	}
	_ = pc.Close() // 客户端挂断 → 服务端 PeerConnection 状态变化 → 会话取消
	time.Sleep(500 * time.Millisecond)
	return aerr
}

func liveSessions(addr string) (int, error) {
	resp, err := http.Get("http://" + addr + "/v1/sessions")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var list []json.RawMessage
	err = json.NewDecoder(resp.Body).Decode(&list)
	return len(list), err
}
