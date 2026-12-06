package node

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// 到另一台机器的点对点链路：经常开节点牵线建一条长期的 WebRTC 链路，之后每次调用（调模型、推字、量往返）
// 只在上面开一条新通道。调别人模型的 node driver 和替 A 把字推给 B 的中继共用这一套。
// 链路两端的身份不靠牵线：每条通道上的节点握手绑了双方 DTLS 指纹，牵线的人偷换 SDP 时握手对不上。

// Signal 把本机的 offer 交给对方、换回 answer（一般经常开节点，见 ViaRendezvous）。
type Signal func(ctx context.Context, offer []byte) (answer []byte, err error)

// ViaRendezvous 返回经常开节点牵线的 Signal：凭 token（常开节点主人签的、或往下分出来的牵线凭证）把 offer 交给 target。
func ViaRendezvous(id *stream.Identity, url, token, target string) Signal {
	return func(ctx context.Context, offer []byte) ([]byte, error) {
		conn, err := streamws.Dial(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("node: 连常开节点：%w", err)
		}
		return Connect(ctx, conn, DialOptions{Identity: id, Token: token}, target, offer)
	}
}

// Peer 管到一台机器的点对点链路：没有或断了时经牵线建一条，之后复用。零值可用，RTC、Idle 在第一次用之前设好。
type Peer struct {
	RTC streamrtc.Config
	// Idle 非零时，链路上没有通道、且这么久没开过新通道就关掉：中继替很多人推字，不一直挂着用不上的链路。
	// 零表示一直留着（调用方借的那台，下次调用省掉牵线）。
	Idle time.Duration

	mu   sync.Mutex
	link *streamrtc.Link
	used time.Time
}

// linkOpenTimeout：在已有链路上开一条通道的上限。活着的链路上只要一个往返。
const linkOpenTimeout = 3 * time.Second

// WithConn 拿一条到对方的连接交给 fn（握手在 fn 里做）。旧链路上通道常常能「打开」（发起方不等对方确认），
// 握手却读不到东西或马上断：对方已经不是建链时那个进程了。这种情况丢掉旧链路、重新牵线再试一次；
// 对方明确回的错误（RemoteError）和本机取消不重试。
func (p *Peer) WithConn(ctx context.Context, sig Signal, fn func(stream.Conn) error) error {
	c, reused, err := p.open(ctx, sig)
	if err != nil {
		return err
	}
	err = fn(c)
	var re *RemoteError
	if err == nil || !reused || ctx.Err() != nil || errors.As(err, &re) {
		return err
	}
	p.mu.Lock()
	l := p.link
	p.mu.Unlock()
	if l != nil {
		p.drop(l)
	}
	if c, _, err = p.open(ctx, sig); err != nil {
		return err
	}
	return fn(c)
}

// open 在链路上开一条新通道（链路没有或断了先建）。reused 表示用的是之前建好的链路。
func (p *Peer) open(ctx context.Context, sig Signal) (c stream.Conn, reused bool, err error) {
	l, reused, err := p.get(ctx, sig)
	if err != nil {
		return nil, false, err
	}
	if !reused {
		c, err = l.Open(ctx)
		return c, false, err
	}
	// 对方重启过（或网络换了）而链路还没被判定断开时，在旧链路上开通道可能一直等不到打开。
	// 给它几秒，不行就丢掉旧链路重新牵线一次。
	octx, cancel := context.WithTimeout(ctx, linkOpenTimeout)
	c, err = l.Open(octx)
	cancel()
	if err == nil || ctx.Err() != nil {
		return c, err == nil, err
	}
	p.drop(l)
	if l, _, err = p.get(ctx, sig); err != nil {
		return nil, false, err
	}
	c, err = l.Open(ctx)
	return c, false, err
}

func (p *Peer) get(ctx context.Context, sig Signal) (*streamrtc.Link, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock() // 建链期间别的调用等着用同一条，不各建各的
	p.used = time.Now()
	if p.link != nil {
		select {
		case <-p.link.Done():
		default:
			return p.link, true, nil
		}
	}
	l, err := streamrtc.DialLink(ctx, p.RTC, sig)
	if err != nil {
		return nil, false, err
	}
	p.link = l
	if p.Idle > 0 {
		go p.reap(l)
	}
	return l, false, nil
}

// reap 在链路闲置超过 Idle 时关掉它（链路断了就退出）。
func (p *Peer) reap(l *streamrtc.Link) {
	t := time.NewTicker(max(p.Idle/4, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-l.Done():
			return
		case <-t.C:
			p.mu.Lock()
			idle := p.link == l && l.Conns() == 0 && time.Since(p.used) >= p.Idle
			p.mu.Unlock()
			if idle {
				p.drop(l)
				return
			}
		}
	}
}

// drop 关掉一条判定为死了（或闲置）的链路；已经被别的调用换掉的不动。
func (p *Peer) drop(l *streamrtc.Link) {
	p.mu.Lock()
	if p.link == l {
		p.link = nil
	}
	p.mu.Unlock()
	l.Close()
}

// Done 报告现在没有活着的链路（从没建过、断了或闲置关掉了）：持有很多 Peer 的一方据此清理。
func (p *Peer) Done() bool {
	p.mu.Lock()
	l := p.link
	p.mu.Unlock()
	if l == nil {
		return true
	}
	select {
	case <-l.Done():
		return true
	default:
		return false
	}
}

// Close 断开链路。之后再用会重新牵线。
func (p *Peer) Close() {
	p.mu.Lock()
	l := p.link
	p.link = nil
	p.mu.Unlock()
	if l != nil {
		l.Close()
	}
}
