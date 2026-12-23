package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
)

// 直连由给的一方发起，连接信息经会话转交。两台设备之间只建一次点对点链路，之后每份内容
// 在上面开一条连接。收的一方当场签一张只准送这一份的凭证，双方借它互相证明身份，
// 握手绑定了加密通道，转交的服务换掉连接信息也混不进来。

const (
	reachWithin = 5 * time.Second  // 连不上就走别的路
	retryAfter  = 10 * time.Minute // 刚连不上的，过一阵再试
)

type directLinks struct {
	mu     sync.Mutex
	peers  map[string]*directPeer
	closed bool
}

type directPeer struct {
	dial     sync.Mutex // 一次只建一条
	out      *streamrtc.Link
	in       *streamrtc.Link
	failedAt time.Time
}

// signal 是经服务转交的内容。Offer 为空表示用已有的链路。
type signal struct {
	Offer  json.RawMessage `json:",omitempty"`
	Answer json.RawMessage `json:",omitempty"`
	Token  string          `json:",omitempty"`
	Lost   bool            `json:",omitempty"` // 收的一方没有链路了，要重建
}

func (d *directLinks) init() { d.peers = make(map[string]*directPeer) }

func (d *directLinks) peer(id string) *directPeer {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return &directPeer{}
	}
	p := d.peers[id]
	if p == nil {
		p = &directPeer{}
		d.peers[id] = p
	}
	return p
}

func (d *directLinks) drop(id string) {
	d.mu.Lock()
	p := d.peers[id]
	delete(d.peers, id)
	d.mu.Unlock()
	d.release(p)
}

func (d *directLinks) release(p *directPeer) {
	if p == nil {
		return
	}
	d.mu.Lock()
	links := []*streamrtc.Link{p.out, p.in}
	p.out, p.in = nil, nil
	d.mu.Unlock()
	for _, l := range links {
		if l != nil {
			l.Close()
		}
	}
}

func (d *directLinks) close() {
	d.mu.Lock()
	peers := d.peers
	d.peers, d.closed = nil, true
	d.mu.Unlock()
	for _, p := range peers {
		d.release(p)
	}
}

func alive(l *streamrtc.Link) bool {
	if l == nil {
		return false
	}
	select {
	case <-l.Done():
		return false
	default:
		return true
	}
}

var errUnreachable = errors.New("exchange: 直连不通")

// reach 接通直连，返回已握手的连接和实测单程。
func (s *Session) reach(f *flow) (*node.TalkConn, routing.Delay, error) {
	var unknown routing.Delay
	p := s.direct.peer(f.peer)
	p.dial.Lock()
	defer p.dial.Unlock()
	if !p.failedAt.IsZero() && time.Since(p.failedAt) < retryAfter {
		return nil, unknown, errUnreachable
	}
	ctx, cancel := context.WithTimeout(f.ctx, reachWithin)
	defer cancel()
	tc, delay, err := s.connect(ctx, f, p)
	if err != nil && f.ctx.Err() == nil {
		p.failedAt = time.Now()
	}
	return tc, delay, err
}

func (s *Session) connect(ctx context.Context, f *flow, p *directPeer) (*node.TalkConn, routing.Delay, error) {
	var unknown routing.Delay
	ask := func(ctx context.Context, q signal) (signal, error) {
		var r signal
		raw, err := json.Marshal(q)
		if err != nil {
			return r, err
		}
		if err := s.send(ctx, message{Op: opSignal, ID: f.id, Signal: raw}); err != nil {
			return r, err
		}
		select {
		case raw := <-f.signal:
			return r, strict(raw, &r)
		case <-ctx.Done():
			return r, ctx.Err()
		}
	}
	s.direct.mu.Lock()
	link := p.out
	s.direct.mu.Unlock()
	var token string
	if alive(link) {
		r, err := ask(ctx, signal{})
		if err != nil {
			return nil, unknown, err
		}
		if token = r.Token; r.Lost {
			link.Close()
			link = nil
		}
	} else {
		link = nil
	}
	if link == nil {
		var err error
		link, err = streamrtc.DialLink(ctx, *s.opt.Direct, func(ctx context.Context, offer []byte) ([]byte, error) {
			r, err := ask(ctx, signal{Offer: offer})
			token = r.Token
			return r.Answer, err
		})
		if err != nil {
			return nil, unknown, err
		}
		s.direct.mu.Lock()
		closed := s.direct.closed
		if !closed {
			p.out = link
		}
		s.direct.mu.Unlock()
		if closed {
			link.Close()
			return nil, unknown, node.ErrClosed
		}
	}
	t, err := stream.ParseToken(token)
	if err != nil || stream.EncodeID(t.Addr().Owner) != f.peer {
		return nil, unknown, stream.ErrForbidden
	}
	c, err := link.Open(ctx)
	if err != nil {
		return nil, unknown, err
	}
	call, err := node.Open(ctx, c, node.DialOptions{Identity: s.opt.Identity, Token: token}, node.Request{Op: node.OpFlow})
	if err != nil {
		return nil, unknown, err
	}
	return call.Talk(), routing.Delay{Duration: call.HandshakeRTT() / 2, Basis: routing.Measured}, nil
}

// answer 在收的一方回应连接信息，附上只准送这一份的凭证。
func (s *Session) answer(f *flow, raw json.RawMessage) {
	var q signal
	if s.opt.Direct == nil || strict(raw, &q) != nil {
		return
	}
	var r signal
	var err error
	p := s.direct.peer(f.peer)
	if len(q.Offer) == 0 {
		s.direct.mu.Lock()
		r.Lost = !alive(p.in)
		s.direct.mu.Unlock()
	} else {
		var link *streamrtc.Link
		link, r.Answer, err = streamrtc.AcceptLink(f.ctx, *s.opt.Direct, q.Offer, func(c stream.Conn) { s.accept(f.peer, c) })
		if err != nil {
			return
		}
		s.direct.mu.Lock()
		old := p.in
		p.in = link
		closed := s.direct.closed
		s.direct.mu.Unlock()
		if old != nil {
			old.Close()
		}
		if closed {
			link.Close()
			return
		}
	}
	if r.Token, err = issue(s.opt.Identity, f.peer, time.Now().Add(12*time.Hour), stream.RightFlow, "direct/"+f.id); err != nil {
		return
	}
	if raw, err = json.Marshal(r); err == nil {
		_ = s.send(f.ctx, message{Op: opSignal, ID: f.id, Signal: raw})
	}
}

// accept 只收下对方那台设备送来的、本机正在要的那一份。
func (s *Session) accept(from string, c stream.Conn) {
	sc, err := node.Accept(s.ctx, c, node.AcceptOptions{Identity: s.opt.Identity})
	if err != nil {
		return
	}
	use, id := purpose(sc.Caller().Grant)
	s.mu.Lock()
	f := s.flows[id]
	ok := use == "direct" && f != nil && !f.giving && f.peer == from && f.peer == sc.Caller().ID && f.link == nil && f.ctx.Err() == nil
	s.mu.Unlock()
	if !ok || sc.Request().Op != node.OpFlow {
		sc.Reject(stream.ErrForbidden)
		return
	}
	if err := welcome(f.ctx, sc); err != nil {
		sc.Close()
		return
	}
	s.arrived(f, sc.Talk())
}
