// Package rtcgw 是 WebRTC 入口（Pion v4）。
//
//	POST /v1/rtc/offer?profile=echo   请求体/响应体都是 {"type":"offer|answer","sdp":"…"}
//
// 信令只有这一个 HTTP 来回（等 ICE 收集完成再回 answer，不做 trickle）。
//
// 音频：在网关边界转码——客户端发来的 Opus（48 kHz、20 ms）解码、按模型 Spec 声明的采样率重采样，
// 变成 PCM16 帧送进内核；内核输出的 PCM16 重采样回 48 kHz、编成 Opus 发回。内核其他部分只见 PCM16。
// 模型没声明 Spec 时内核侧用 48 kHz 单声道。转码依赖 cgo + libopus（见 media/opus）；
// 没编进 libopus 的构建里，带音频的 offer 一律回 501「WebRTC 音频不可用」，只有 DataChannel 的连接照常工作。
//
// 抗丢包：NACK（收发两端）+ 抖动缓冲重排；重传也没补上的包，用下一包的带内 FEC 或丢包隐藏补齐。
// 另有 RTCP 收发报告和 TWCC 反馈（让浏览器的带宽估计有数据可用）。都用 Pion 自带的拦截器。
//
// 控制/文本：客户端创建的 DataChannel，消息为 gateway.JSONFrame。
//
// 属于自家网关协议（试验性，版本见 gateway.ProtocolVersion）：响应带 X-Vox-Protocol 头，
// 请求带了不兼容的 X-Vox-Protocol / ?vox_protocol= 时回 400。
package rtcgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/media/opus"
	"github.com/w23x0/Vox/queue"
)

const (
	connectTimeout = 30 * time.Second
	audioBuf       = 50
	otherBuf       = 512

	// NACK 节奏：每 40 ms 汇总一次缺失的序号发出去；抖动缓冲为一个缺口最多等 200 ms，
	// 够一个包挨 NACK 两三次（含重传本身再丢的情况）。只在真丢包时才体现为延迟。
	nackInterval  = 40 * time.Millisecond
	defaultJitter = 200 * time.Millisecond
)

// ErrAudioUnavailable：本构建没有 libopus，不能处理 WebRTC 音频。
var ErrAudioUnavailable = errors.New("WebRTC 音频不可用：此构建未编进 libopus（需要 cgo + libopus 开发包）")

// AudioAvailable 报告本构建能否处理 WebRTC 音频。
func AudioAvailable() bool { return opus.Available }

// ICEServer 是一个 STUN/TURN 服务器。TURN 的用户名和密码只在这里配置，代码里不内置任何第三方凭据。
type ICEServer struct {
	URLs       []string `json:"urls"`                 // 如 "stun:stun.example.org:3478"、"turn:turn.example.org:3478?transport=udp"
	Username   string   `json:"username,omitempty"`   // TURN 用
	Credential string   `json:"credential,omitempty"` // TURN 用
}

// Config 是 WebRTC 入口的配置。零值可用：不配 ICE 服务器，只收集本机地址候选（本机/局域网够用）。
type Config struct {
	ICEServers []ICEServer `json:"ice_servers,omitempty"`
	// JitterWait：抖动缓冲为一个缺口最多等多久（等 NACK 重传），0 = 200 ms。
	JitterWait time.Duration `json:"-"`
	// DisableNACK 关掉 NACK（收发两端），只用于对比测试。
	DisableNACK bool `json:"-"`

	settings  func(*webrtc.SettingEngine) // 测试注入（虚拟网络等）
	onAudioIn func(audioInStats)          // 测试观察：一路输入音频结束时的计数
}

// Gateway 持有一个共享的 webrtc.API：编解码表和拦截器只建一次，所有连接复用。
type Gateway struct {
	api     *webrtc.API
	resolve gateway.Resolver
	cfg     Config
	ice     []webrtc.ICEServer
}

// opusCodec 是唯一注册的编解码：WebRTC 惯例的 opus/48000/2，开带内 FEC。
var opusCodec = webrtc.RTPCodecCapability{
	MimeType: webrtc.MimeTypeOpus, ClockRate: rtcRate, Channels: 2,
	SDPFmtpLine: "minptime=10;useinbandfec=1",
}

// New 创建 WebRTC 入口。ICE 服务器配置有误（URL 写错、TURN 缺凭据）在这里就报错。
func New(resolve gateway.Resolver, cfg Config) (*Gateway, error) {
	if cfg.JitterWait <= 0 {
		cfg.JitterWait = defaultJitter
	}
	api, err := newAPI(cfg)
	if err != nil {
		return nil, err
	}
	g := &Gateway{api: api, resolve: resolve, cfg: cfg}
	for _, s := range cfg.ICEServers {
		g.ice = append(g.ice, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
	}
	// 建一个不连接的 PeerConnection 让 Pion 校验 ICE 配置，免得等到第一个客户端来才发现写错了。
	pc, err := g.api.NewPeerConnection(webrtc.Configuration{ICEServers: g.ice})
	if err != nil {
		return nil, fmt.Errorf("rtcgw: ICE 服务器配置: %w", err)
	}
	_ = pc.Close()
	return g, nil
}

// newAPI 建编解码表（只有 Opus）和拦截器链。
func newAPI(cfg Config) (*webrtc.API, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opusCodec, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	reg := &interceptor.Registry{}
	if !cfg.DisableNACK {
		// ConfigureNack 只给视频登记 nack 反馈；语音也要，所以再给音频登记一次。
		if err := webrtc.ConfigureNackWithOptions(me, reg, []nack.GeneratorOption{nack.GeneratorInterval(nackInterval)}); err != nil {
			return nil, err
		}
		me.RegisterFeedback(webrtc.RTCPFeedback{Type: "nack"}, webrtc.RTPCodecTypeAudio)
	}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		return nil, err
	}
	if err := webrtc.ConfigureTWCCSender(me, reg); err != nil {
		return nil, err
	}
	var se webrtc.SettingEngine
	if cfg.settings != nil {
		cfg.settings(&se)
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)), nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gateway.WithProtocol(http.HandlerFunc(g.offer)).ServeHTTP(w, r)
}

func (g *Gateway) offer(w http.ResponseWriter, r *http.Request) {
	t, err := g.resolve(r)
	if err != nil {
		http.Error(w, err.Error(), gateway.HTTPStatus(err))
		return
	}
	var offer webrtc.SessionDescription
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&offer); err != nil {
		http.Error(w, "bad offer: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !opus.Available && offersAudio(offer) {
		http.Error(w, ErrAudioUnavailable.Error(), http.StatusNotImplemented)
		return
	}

	// 会话不能挂在 r.Context() 上：这个 HTTP 请求回完 answer 就结束了，而媒体连接要一直活着。
	// 所以用 Background 起头（租户/引擎关闭仍会经由 AfterFunc 级联过来），
	// 生命周期改由 PeerConnection 的连接状态驱动。
	sess, err := t.Open(context.Background(), engine.OpenOptions{Profile: r.URL.Query().Get("profile"), Mode: contract.Duplex})
	if err != nil {
		http.Error(w, err.Error(), gateway.HTTPStatus(err))
		return
	}
	answer, err := g.connect(r.Context(), sess, offer)
	if err != nil {
		sess.Cancel()
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Vox-Session", sess.ID())
	_ = json.NewEncoder(w).Encode(answer)
}

// offersAudio 报告 offer 里有没有启用的音频媒体段。
func offersAudio(offer webrtc.SessionDescription) bool {
	sd, err := offer.Unmarshal()
	if err != nil {
		return strings.Contains(offer.SDP, "m=audio ")
	}
	for _, m := range sd.MediaDescriptions {
		if m.MediaName.Media == "audio" && m.MediaName.Port.Value != 0 {
			return true
		}
	}
	return false
}

func (g *Gateway) connect(reqCtx context.Context, sess *engine.Session, offer webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	var spec *contract.Spec
	if s, ok := sess.Spec(); ok {
		spec = &s
	}
	inFmt, wantIn, err := pcmFormat(spec, false)
	if err != nil {
		return nil, err
	}
	outFmt, wantOut, err := pcmFormat(spec, true)
	if err != nil {
		return nil, err
	}

	pc, err := g.api.NewPeerConnection(webrtc.Configuration{ICEServers: g.ice})
	if err != nil {
		return nil, err
	}
	// 会话结束 → 关闭 PeerConnection（释放 ICE/DTLS/SCTP 的全部 goroutine）。
	context.AfterFunc(sess.Context(), func() { _ = pc.Close() })

	var out *webrtc.TrackLocalStaticSample
	if opus.Available {
		out, err = webrtc.NewTrackLocalStaticSample(opusCodec, "audio", "vox")
		if err != nil {
			return nil, err
		}
		sender, err := pc.AddTrack(out)
		if err != nil {
			return nil, err
		}
		// 必须持续读对端发来的 RTCP：NACK 响应、RTT 估计都在这条读路径上由拦截器处理。
		go drainRTCP(sender.Read)
	}

	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateClosed:
			sess.Cancel()
		}
	})
	time.AfterFunc(connectTimeout, func() {
		if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			sess.Cancel()
		}
	})

	var inOnce sync.Once
	pc.OnTrack(func(tr *webrtc.TrackRemote, rx *webrtc.RTPReceiver) {
		go drainRTCP(rx.Read) // 对端的发送报告，接收报告拦截器要用
		if tr.Kind() != webrtc.RTPCodecTypeAudio || !wantIn {
			return
		}
		inOnce.Do(func() { // 只取第一路音频；其余轨道不读，Pion 的接收缓冲满了自然丢包
			go func() {
				st, _ := runAudioIn(sess, tr, inFmt, g.cfg.JitterWait)
				if g.cfg.onAudioIn != nil {
					g.cfg.onAudioIn(st)
				}
			}()
		})
	})

	dcReady := make(chan *webrtc.DataChannel, 1)
	var once sync.Once
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnOpen(func() { once.Do(func() { dcReady <- dc }) })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { onControl(sess, msg) })
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		return nil, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return nil, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return nil, err
	}
	select {
	case <-gathered:
	case <-reqCtx.Done():
		return nil, reqCtx.Err()
	}

	var audio *hub.Subscription
	if out != nil && wantOut {
		audio = sess.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	}
	other := sess.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	sess.Start()
	if audio != nil {
		go func() {
			if err := runAudioOut(sess.Context(), out, audio, outFmt); err != nil {
				sess.Cancel()
			}
		}()
	}
	go writeControl(sess, other, dcReady)
	return pc.LocalDescription(), nil
}

func drainRTCP(read func([]byte) (int, interceptor.Attributes, error)) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := read(buf); err != nil {
			return
		}
	}
}

// writeControl 等 DataChannel 打开后，把文本/控制帧以 JSON 发出。
func writeControl(sess *engine.Session, sub *hub.Subscription, ready <-chan *webrtc.DataChannel) {
	var dc *webrtc.DataChannel
	select {
	case dc = <-ready:
	case <-sess.Context().Done():
		return
	}
	_ = dc.SendText(mustJSON(gateway.ToJSON(contract.Control(gateway.CtlSession, []byte(sess.ID())))))
	for f := range sub.C() {
		if err := dc.SendText(mustJSON(gateway.ToJSON(f))); err != nil {
			return
		}
	}
}

func onControl(sess *engine.Session, msg webrtc.DataChannelMessage) {
	var f contract.Frame
	var err error
	if msg.IsString {
		var j gateway.JSONFrame
		if err = json.Unmarshal(msg.Data, &j); err == nil {
			f, err = j.Frame()
		}
	} else {
		f, err = gateway.DecodeBinary(msg.Data)
	}
	if err != nil {
		return
	}
	if f.IsControl(gateway.CtlEnd) {
		sess.CloseInput()
		return
	}
	// 回调在 SCTP 读循环里执行；Reliable 输入满时这里阻塞，背压自然传回对端。
	_ = sess.Send(sess.Context(), f)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
