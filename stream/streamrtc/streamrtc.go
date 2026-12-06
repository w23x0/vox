// Package streamrtc 让流协议跑在 WebRTC DataChannel 上：两台机器点对点直连，不经中继。
//
// 信令用一次 HTTP POST 交换 offer/answer（不做 trickle，候选收齐再发），和 rtcgw 一样；
// 能直接访问到对方 HTTP 端口时（同一局域网、或对方有公网地址）就能建立直连。
// 双方都在 NAT 后面时需要配 STUN/TURN，或者退回经中继（streamws）。
//
// DataChannel 用默认的有序、可靠模式：流协议要求顺序（帧加密靠序号防重放）。
// 音频以后要走不可靠通道时再单开一条，不在这一层改语义。
package streamrtc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/stream"
)

const (
	label          = "vox-stream"
	connectTimeout = 15 * time.Second
	recvBuf        = 256
	// 发送缓冲超过这么多就等它降下来，免得一个慢对端把内存吃光。
	highWater = 1 << 20
	lowWater  = 256 << 10
)

// Config 是 WebRTC 的配置。零值可用：只用本机地址候选（本机 / 局域网够用）。
type Config struct {
	ICEServers []webrtc.ICEServer
	// Settings：给测试注入网络设置。
	Settings func(*webrtc.SettingEngine)
}

func (c Config) api() *webrtc.API {
	var se webrtc.SettingEngine
	if c.Settings != nil {
		c.Settings(&se)
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}

// Handler 返回一个 http.Handler：收 POST 来的 offer，回 answer；DataChannel 打开后交给 h.Serve。
// 鉴权全在流协议里，这一层不认 cookie，所以跨源 POST 也拿不到别人的身份。
func Handler(h *stream.Host, cfg Config) http.Handler {
	api := cfg.api()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST offer", http.StatusMethodNotAllowed)
			return
		}
		var offer webrtc.SessionDescription
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&offer); err != nil {
			http.Error(w, "bad offer: "+err.Error(), http.StatusBadRequest)
			return
		}
		pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: cfg.ICEServers})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var once sync.Once
		pc.OnDataChannel(func(dc *webrtc.DataChannel) {
			if dc.Label() != label {
				return
			}
			once.Do(func() {
				c := wrap(pc, dc)
				dc.OnOpen(func() { go h.Serve(context.Background(), c) })
			})
		})
		time.AfterFunc(connectTimeout, func() {
			if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
				_ = pc.Close()
			}
		})
		answer, err := negotiate(r.Context(), pc, &offer)
		if err != nil {
			_ = pc.Close()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	})
}

// negotiate：有 offer 就回 answer，没有就出 offer；都等候选收齐。
func negotiate(ctx context.Context, pc *webrtc.PeerConnection, offer *webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	var sd webrtc.SessionDescription
	var err error
	if offer != nil {
		if err = pc.SetRemoteDescription(*offer); err != nil {
			return nil, err
		}
		sd, err = pc.CreateAnswer(nil)
	} else {
		sd, err = pc.CreateOffer(nil)
	}
	if err != nil {
		return nil, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(sd); err != nil {
		return nil, err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return pc.LocalDescription(), nil
}

// Dial 向 url（对方 Handler 的地址）发起点对点连接，DataChannel 打开后返回。
func Dial(ctx context.Context, url string, cfg Config) (stream.Conn, error) {
	pc, err := cfg.api().NewPeerConnection(webrtc.Configuration{ICEServers: cfg.ICEServers})
	if err != nil {
		return nil, err
	}
	dc, err := pc.CreateDataChannel(label, nil)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	c := wrap(pc, dc)
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })

	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	offer, err := negotiate(ctx, pc, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	answer, err := post(ctx, url, offer)
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := pc.SetRemoteDescription(*answer); err != nil {
		c.Close()
		return nil, err
	}
	select {
	case <-opened:
		return c, nil
	case <-c.done:
		return nil, errors.New("streamrtc: 连接失败")
	case <-ctx.Done():
		c.Close()
		return nil, fmt.Errorf("streamrtc: 建立直连超时（双方都在 NAT 后面时需要 STUN/TURN 或改走中继）：%w", ctx.Err())
	}
}

func post(ctx context.Context, url string, offer *webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	body, _ := json.Marshal(offer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("streamrtc: 信令失败 %s：%s", resp.Status, bytes.TrimSpace(msg))
	}
	var answer webrtc.SessionDescription
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer); err != nil {
		return nil, err
	}
	return &answer, nil
}

// conn 把一条 DataChannel 包成 stream.Conn。pc 非 nil 时这条连接独占 PeerConnection，关闭时一起关；
// 为 nil 时 PeerConnection 归 Link 管，关闭只关这条 DataChannel。
type conn struct {
	pc      *webrtc.PeerConnection
	link    *Link
	dc     *webrtc.DataChannel
	in     chan []byte
	low    chan struct{}
	done   chan struct{}
	once   sync.Once
	pcDown chan struct{}
	pcOnce sync.Once
	// rclosed：对端关了这条 DataChannel（链路上的连接用它判断「对方收到最后一条了」）。
	rclosed chan struct{}
	rOnce   sync.Once
}

func wrap(pc *webrtc.PeerConnection, dc *webrtc.DataChannel) *conn {
	c := wrapDC(dc, nil)
	c.pc = pc
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateClosed:
			c.pcOnce.Do(func() { close(c.pcDown) })
			c.Close()
		}
	})
	return c
}

func wrapDC(dc *webrtc.DataChannel, l *Link) *conn {
	c := &conn{dc: dc, link: l, in: make(chan []byte, recvBuf), low: make(chan struct{}, 1), done: make(chan struct{}), pcDown: make(chan struct{}), rclosed: make(chan struct{})}
	dc.SetBufferedAmountLowThreshold(lowWater)
	dc.OnBufferedAmountLow(func() {
		select {
		case c.low <- struct{}{}:
		default:
		}
	})
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		// 阻塞在这里就是背压：SCTP 不再读，对端的发送缓冲会涨上去。
		select {
		case c.in <- m.Data:
		case <-c.done:
		}
	})
	dc.OnClose(func() {
		c.rOnce.Do(func() { close(c.rclosed) })
		c.shut(false)
	})
	return c
}

func (c *conn) Send(ctx context.Context, msg []byte) error {
	if len(msg) > stream.MaxMessage {
		return stream.ErrTooLarge
	}
	for c.dc.BufferedAmount() > highWater {
		select {
		case <-c.low:
		case <-c.done:
			return stream.ErrConnClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-c.done:
		return stream.ErrConnClosed
	default:
	}
	return c.dc.Send(msg)
}

func (c *conn) Recv(ctx context.Context) ([]byte, error) {
	select {
	case m := <-c.in:
		return m, nil
	default:
	}
	select {
	case m := <-c.in:
		return m, nil
	case <-c.done:
		return nil, stream.ErrConnClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close 优雅关闭：先等发送缓冲清空、关掉 DataChannel（SCTP 保证它排在已发数据之后），
// 再等对端也关掉，最后关 PeerConnection。直接关 PeerConnection 会丢掉还没送达的消息——
// 服务端拒绝握手时最后那条错误说明就会丢，客户端只看到「连接断了」。
func (c *conn) Close() error { c.shut(true); return nil }

// shut：wait 为 true 时等对端先关 PeerConnection；对端已经关了 DataChannel 时就不用等。
func (c *conn) shut(wait bool) {
	c.once.Do(func() {
		close(c.done)
		go func() { // pc.Close 会等回调结束，不能在回调里同步调用
			deadline := time.Now().Add(time.Second)
			for c.dc.BufferedAmount() > 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if c.pc == nil {
				// 链路上的连接：PeerConnection 不归它关。先等对端关这条通道（它读完最后一条就会关），
				// 再自己关——SCTP 的流重置可能抢在还没送达的数据前面，直接关会丢掉最后那条（比如拒绝原因）。
				if wait {
					select {
					case <-c.rclosed:
					case <-time.After(2 * time.Second):
					}
				}
				_ = c.dc.Close()
				if c.link != nil {
					c.link.forget(c)
				}
				return
			}
			_ = c.dc.Close()
			if wait {
				select {
				case <-c.pcDown:
				case <-time.After(2 * time.Second):
				}
			}
			_ = c.pc.Close()
		}()
	})
}
