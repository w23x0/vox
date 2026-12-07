// Package streamrtc 把 WebRTC DataChannel 适配成 stream.Conn，供两个节点点对点复用连接（Link）。
//
// 信令由上层（如 node.Rendezvous）交换完整的 offer / answer（不做 trickle）。
package streamrtc

import (
	"context"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/stream"
)

const (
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

// conn 把一条 DataChannel 包成 stream.Conn。PeerConnection 归 Link 管，关闭只关这条 DataChannel。
type conn struct {
	link    *Link
	dc      *webrtc.DataChannel
	in      chan []byte
	low     chan struct{}
	done    chan struct{}
	once    sync.Once
	rclosed chan struct{}
	rOnce   sync.Once
}

func wrapDC(dc *webrtc.DataChannel, l *Link) *conn {
	c := &conn{dc: dc, link: l, in: make(chan []byte, recvBuf), low: make(chan struct{}, 1), done: make(chan struct{}), rclosed: make(chan struct{})}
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

// Close 优雅关闭：先等发送缓冲清空，再等对端读完最后一条并关掉通道（避免 SCTP 重置把最后一条错误消息丢掉）。
func (c *conn) Close() error { c.shut(true); return nil }

func (c *conn) shut(wait bool) {
	c.once.Do(func() {
		close(c.done)
		go func() {
			deadline := time.Now().Add(time.Second)
			for c.dc.BufferedAmount() > 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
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
		}()
	})
}
