// Package rtcgw 是 WebRTC 入口（Pion v4）。
//
//	POST /v1/rtc/offer?profile=echo   请求体/响应体都是 {"type":"offer|answer","sdp":"…"}
//
// 信令只有这一个 HTTP 来回（等 ICE 收集完成再回 answer，不做 trickle）。
// 音频：客户端的 Opus RTP 包原样变成音频帧（不解码），RTP 序号/时间戳映射到帧的 Seq/TS；
// 输出的音频帧再打包成 RTP 发回。控制/文本：客户端创建的 DataChannel，消息为 gateway.JSONFrame。
package rtcgw

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

const (
	connectTimeout = 30 * time.Second
	defaultFrame   = 20 * time.Millisecond
	audioBuf       = 50
	otherBuf       = 512
)

// Gateway 持有一个共享的 webrtc.API：编解码表和拦截器只建一次，所有连接复用。
type Gateway struct {
	api     *webrtc.API
	resolve gateway.Resolver
}

// New 创建 WebRTC 入口。
func New(resolve gateway.Resolver) (*Gateway, error) {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	// 刻意不注册默认拦截器（NACK/RTCP 报告/TWCC）：那需要直接依赖 pion/interceptor，
	// 而语音 Opus 本身靠 FEC/PLC 抗丢包，骨架阶段不需要重传。
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	return &Gateway{api: api, resolve: resolve}, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

func (g *Gateway) connect(reqCtx context.Context, sess *engine.Session, offer webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	pc, err := g.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	// 会话结束 → 关闭 PeerConnection（释放 ICE/DTLS/SCTP 的全部 goroutine）。
	context.AfterFunc(sess.Context(), func() { _ = pc.Close() })

	out, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "vox")
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(out)
	if err != nil {
		return nil, err
	}
	// 持续读掉对端发来的 RTCP，否则缓冲会堆积。
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()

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

	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { go readTrack(sess, tr) })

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

	audio := sess.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	other := sess.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	sess.Start()
	go writeAudio(out, audio)
	go writeControl(sess, other, dcReady)
	return pc.LocalDescription(), nil
}

// readTrack 把收到的 RTP 包变成音频帧。载荷原样透传，内核不解码。
func readTrack(sess *engine.Session, tr *webrtc.TrackRemote) {
	clock := int64(tr.Codec().ClockRate)
	if clock == 0 {
		clock = 48000
	}
	var ext seqExtender
	var baseTS uint32
	first := true
	for {
		pkt, _, err := tr.ReadRTP() // 每次返回新分配的缓冲，可以直接交出去
		if err != nil {
			return // 连接关闭
		}
		if first {
			baseTS, first = pkt.Timestamp, false
		}
		f := contract.Frame{
			Kind:  contract.KindAudio,
			Seq:   ext.extend(pkt.SequenceNumber),
			TS:    int64(pkt.Timestamp-baseTS) * 1_000_000 / clock, // uint32 减法自然处理回绕
			Codec: contract.CodecOpus,
			Data:  pkt.Payload,
		}
		if err := sess.Send(sess.Context(), f); err != nil {
			return
		}
	}
}

// seqExtender 把 16 位 RTP 序号扩展成 64 位单调序号（处理 65535 → 0 的回绕）。
type seqExtender struct {
	started bool
	last    uint16
	cycles  uint64
}

func (e *seqExtender) extend(s uint16) uint64 {
	if e.started && s < e.last && e.last-s > 0x8000 {
		e.cycles++
	}
	if !e.started || int16(s-e.last) > 0 { // 只在前进时更新 last，乱序的旧包不打乱基准
		e.last = s
	}
	e.started = true
	return e.cycles<<16 | uint64(s)
}

// writeAudio 把音频帧打包成 RTP 发出。用帧的 Seq 跳号告诉打包器丢了几个包，
// 这样对端看到的 RTP 序号也是跳的，能正确做丢包隐藏。
func writeAudio(out *webrtc.TrackLocalStaticSample, sub *hub.Subscription) {
	var prevSeq uint64
	var prevTS int64
	first := true
	for f := range sub.C() {
		if f.Codec != contract.CodecOpus {
			continue // 骨架不转码：非 Opus 音频无法走 RTP
		}
		s := media.Sample{Data: f.Data, Duration: defaultFrame}
		if !first && f.Seq > prevSeq {
			gap := f.Seq - prevSeq // 正常为 1
			if d := time.Duration(f.TS-prevTS) * time.Microsecond / time.Duration(gap); d > 0 && d < time.Second {
				s.Duration = d
			}
			if gap > 1 && gap < 1<<16 {
				s.PrevDroppedPackets = uint16(gap - 1)
			}
		}
		prevSeq, prevTS, first = f.Seq, f.TS, false
		// 写失败（连接已断）不退出：会话结束时订阅会关闭，循环自然结束。
		_ = out.WriteSample(s)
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
