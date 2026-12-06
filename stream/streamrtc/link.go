package streamrtc

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/stream"
)

// Link 是两台机器之间一条长期的 PeerConnection，上面每条 DataChannel 是一条 stream.Conn。
//
// 节点之间调模型时，一次调用一条连接；如果每次调用都重新走一遍信令和 ICE，首字延迟里就多了
// 几百毫秒（跨 NAT 时更多）。所以两台机器之间只建一次 PeerConnection，之后每次调用只开一条新的
// DataChannel（SCTP 上开新流，不用重新协商）。
//
// 信令交给调用方（DialLink 的 signal 函数）：可以是 HTTP POST、也可以经常开节点转交（node.Connect）。
// 不做 trickle，候选收齐再交换。
type Link struct {
	pc   *webrtc.PeerConnection
	ctrl *webrtc.DataChannel // 建链时必须至少有一条 DataChannel，SDP 里才有数据通道那一段

	onConn func(stream.Conn)

	mu      sync.Mutex
	conns   map[*conn]struct{}
	closed  bool
	binding []byte

	up   chan struct{}
	done chan struct{}
	once sync.Once
}

const (
	linkLabel = "vox-link"
	callLabel = "vox-call"
)

// DialLink 发起一条点对点链路：生成 offer、交给 signal 换回 answer、等连上。
func DialLink(ctx context.Context, cfg Config, signal func(ctx context.Context, offer []byte) ([]byte, error)) (*Link, error) {
	pc, err := cfg.api().NewPeerConnection(webrtc.Configuration{ICEServers: cfg.ICEServers})
	if err != nil {
		return nil, err
	}
	l := newLink(pc, nil)
	l.ctrl, err = pc.CreateDataChannel(linkLabel, nil)
	if err != nil {
		l.Close()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	offer, err := negotiate(ctx, pc, nil)
	if err != nil {
		l.Close()
		return nil, err
	}
	raw, _ := json.Marshal(offer)
	ansRaw, err := signal(ctx, raw)
	if err != nil {
		l.Close()
		return nil, err
	}
	var answer webrtc.SessionDescription
	if err := json.Unmarshal(ansRaw, &answer); err != nil || answer.Type != webrtc.SDPTypeAnswer {
		l.Close()
		return nil, errors.New("streamrtc: 对方回的不是 answer")
	}
	if err := pc.SetRemoteDescription(answer); err != nil {
		l.Close()
		return nil, err
	}
	select {
	case <-l.up:
		return l, nil
	case <-l.done:
		return nil, errors.New("streamrtc: 点对点连接失败")
	case <-ctx.Done():
		l.Close()
		return nil, fmt.Errorf("streamrtc: 建立点对点连接超时（双方都在 NAT 后面、又没有可用的 STUN 时连不上）：%w", ctx.Err())
	}
}

// AcceptLink 接受对方的 offer，返回 answer。对方之后每开一条 DataChannel，onConn 就收到一条连接（在新 goroutine 里调）。
// 连不上的链路超时后自己关掉。
func AcceptLink(ctx context.Context, cfg Config, offer []byte, onConn func(stream.Conn)) (*Link, []byte, error) {
	var sd webrtc.SessionDescription
	if err := json.Unmarshal(offer, &sd); err != nil || sd.Type != webrtc.SDPTypeOffer {
		return nil, nil, errors.New("streamrtc: 收到的不是 offer")
	}
	pc, err := cfg.api().NewPeerConnection(webrtc.Configuration{ICEServers: cfg.ICEServers})
	if err != nil {
		return nil, nil, err
	}
	l := newLink(pc, onConn)
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		switch dc.Label() {
		case linkLabel:
			l.ctrl = dc
		case callLabel:
			c := l.adopt(dc)
			if c == nil {
				return
			}
			dc.OnOpen(func() { go l.onConn(c) })
		default:
			_ = dc.Close()
		}
	})
	l.closeIfNotUp()
	answer, err := negotiate(ctx, pc, &sd)
	if err != nil {
		l.Close()
		return nil, nil, err
	}
	raw, _ := json.Marshal(answer)
	return l, raw, nil
}

func newLink(pc *webrtc.PeerConnection, onConn func(stream.Conn)) *Link {
	l := &Link{pc: pc, onConn: onConn, conns: map[*conn]struct{}{}, up: make(chan struct{}), done: make(chan struct{})}
	var upOnce sync.Once
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			upOnce.Do(func() { close(l.up) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateClosed:
			go l.Close() // pc.Close 会等回调结束，不能在回调里同步调用
		}
	})
	return l
}

func (l *Link) closeIfNotUp() {
	go func() {
		select {
		case <-l.up:
		case <-l.done:
		case <-time.After(connectTimeout):
			l.Close()
		}
	}()
}

func (l *Link) adopt(dc *webrtc.DataChannel) *conn {
	c := wrapDC(dc, l)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		_ = dc.Close()
		return nil
	}
	l.conns[c] = struct{}{}
	return c
}

func (l *Link) forget(c *conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

// Open 在链路上开一条新连接（一条 DataChannel），打开后返回。
func (l *Link) Open(ctx context.Context) (stream.Conn, error) {
	dc, err := l.pc.CreateDataChannel(callLabel, nil)
	if err != nil {
		return nil, err
	}
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	c := l.adopt(dc)
	if c == nil {
		return nil, stream.ErrConnClosed
	}
	select {
	case <-opened:
		return c, nil
	case <-c.done:
		return nil, stream.ErrConnClosed
	case <-l.done:
		return nil, stream.ErrConnClosed
	case <-ctx.Done():
		c.Close()
		return nil, ctx.Err()
	}
}

// Conns 是链路上还开着的连接数（闲置判断用）。
func (l *Link) Conns() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.conns)
}

// Done 在链路断开后关闭。
func (l *Link) Done() <-chan struct{} { return l.done }

// Close 断开链路和上面所有连接。
func (l *Link) Close() {
	l.once.Do(func() {
		l.mu.Lock()
		l.closed = true
		conns := make([]*conn, 0, len(l.conns))
		for c := range l.conns {
			conns = append(conns, c)
		}
		l.mu.Unlock()
		for _, c := range conns {
			c.shut(false)
		}
		close(l.done)
		_ = l.pc.Close()
	})
}

// Binding 是这条链路的通道绑定值：双方 DTLS 证书指纹（两边各自的本端 + 对端，排序后）的哈希。
// 两端算出来一样；牵线的人偷换了 SDP 里的指纹想夹在中间时，两端就不一样了。
func (l *Link) Binding() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.binding != nil {
		return l.binding
	}
	local, remote := l.pc.LocalDescription(), l.pc.RemoteDescription()
	if local == nil || remote == nil {
		return nil
	}
	fps := append(fingerprints(local.SDP), fingerprints(remote.SDP)...)
	if len(fps) < 2 {
		return nil
	}
	slices.Sort(fps)
	fps = slices.Compact(fps)
	h := sha256.Sum256([]byte("vox-link-binding-v1\n" + strings.Join(fps, "\n")))
	l.binding = h[:]
	return l.binding
}

// Binding 让链路上的每条连接都能交出通道绑定（node.Binder）。
func (c *conn) Binding() []byte {
	if c.link == nil {
		return nil
	}
	return c.link.Binding()
}

func fingerprints(sdp string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(sdp))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if v, ok := strings.CutPrefix(line, "a=fingerprint:"); ok {
			out = append(out, strings.ToLower(strings.TrimSpace(v)))
		}
	}
	return out
}
