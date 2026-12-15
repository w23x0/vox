package flowgw

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// port 是一个可独立停用的接收端。一个会话内的不同来源、通道或语种互不覆盖。
type port struct {
	topic           Topic
	holder, channel string
}
type reader struct {
	key    port
	ctx    context.Context
	stop   context.CancelCauseFunc
	caller node.Caller
	match  *match
	start  chan *hub.Subscription
}

// 每张发布凭证只能有一条上行。匹配的订阅共享已授权的处理和输出，
// 各自排队，慢端、离开和撤权只影响相应订阅。
type group struct {
	id               stream.TokenID
	prefix           string
	hub              *hub.Hub
	ctx              context.Context
	stop             context.CancelCauseFunc
	listeners        map[*match]*hub.Subscription
	started, closing bool
	timer            *time.Timer
}

func (s *Server) activate(r *match) (bool, bool) {
	if r.a.ctx.Err() != nil || r.b.ctx.Err() != nil {
		return false, false
	}
	if r.up == nil {
		return false, true
	}
	dst := r.down
	if dst == nil || dst.ctx.Err() != nil || dst.match != nil || s.readers[dst.key] != dst ||
		!s.authorized(r.a.caller, r.up) || !s.authorized(dst.caller, dst.caller.Grant) {
		return false, false
	}
	id := r.up.IDs[0]
	g := s.groups[id]
	shared := g != nil
	if shared {
		if g.prefix != r.prefix || g.closing || g.ctx.Err() != nil {
			return false, false
		}
	} else {
		p, err := permit(r.up)
		if err != nil {
			return false, false
		}
		if p.Process != nil {
			if s.Processor == nil {
				return false, false
			}
			if _, limit, err := s.Processor.Inspect(p, id); err != nil || limit {
				return false, false
			}
		}
		ctx, stop := context.WithCancelCause(context.Background())
		g = &group{id: id, prefix: r.prefix, hub: hub.New(), ctx: ctx, stop: stop, listeners: make(map[*match]*hub.Subscription)}
		if s.groups == nil {
			s.groups = make(map[stream.TokenID]*group)
		}
		s.groups[id] = g
		// 只有接收端已上线、发布端尚未接入时需要等待期限。
		g.timer = time.AfterFunc(min(time.Until(r.up.NotAfter), 30*time.Second), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !g.started {
				s.abort(g, "offline")
			}
		})
	}
	sub := g.hub.Subscribe(queue.Reliable, 32)
	g.listeners[r] = sub
	dst.match = r
	r.group = g
	dst.start <- sub
	return shared, true
}

func (s *Server) detach(r *match) {
	g := r.group
	if g == nil {
		return
	}
	r.down.stop(node.ErrOffline)
	g.listeners[r].Close()
	delete(g.listeners, r)
	if len(g.listeners) == 0 {
		g.timer.Stop()
		g.stop(node.ErrOffline)
		delete(s.groups, g.id)
		g.hub.Close()
	}
}

func (s *Server) abort(g *group, reason string) {
	for r := range g.listeners {
		s.end(r, reason)
	}
}

// ServeFlow 接 nodegw.Server.Flow，不能用会话凭证打开数据连接。
func (s *Server) ServeFlow(ctx context.Context, sc *node.ServerConn) error {
	c := sc.Caller()
	p, err := permit(c.Grant)
	if err != nil || !s.Relay && s.Processor == nil {
		sc.Reject(stream.ErrForbidden)
		return stream.ErrForbidden
	}
	defer sc.Close()
	if c.ID == p.Topic.Source.Origin {
		return s.publish(ctx, sc, p)
	}
	return s.listen(ctx, sc, p)
}

func welcome(ctx context.Context, sc *node.ServerConn) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return sc.Welcome(ctx, node.Welcome{})
}
func done(tc *node.TalkConn, err error, usage *contract.Usage) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if e := tc.SendDone(ctx, err, usage); err == nil {
		return e
	}
	return err
}

func (s *Server) listen(ctx context.Context, sc *node.ServerConn, p Permit) error {
	c := sc.Caller()
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	key := port{p.Topic, c.ID, p.Channel}
	dst := &reader{key: key, caller: c, ctx: live, stop: stop, start: make(chan *hub.Subscription, 1)}
	s.mu.Lock()
	if s.readers == nil {
		s.readers = make(map[port]*reader)
	}
	if s.readers[key] != nil {
		s.mu.Unlock()
		sc.Reject(node.ErrDenied)
		return node.ErrDenied
	}
	s.readers[key] = dst
	s.mu.Unlock()
	reason := "offline"
	defer func() {
		s.mu.Lock()
		delete(s.readers, key)
		if dst.match != nil {
			s.end(dst.match, reason)
		}
		s.mu.Unlock()
	}()
	if err := welcome(live, sc); err != nil {
		return err
	}
	tc := sc.Talk()
	go func() {
		if _, err := tc.Recv(context.Background()); err != nil {
			stop(node.ErrClosed)
		} else {
			stop(node.ErrBadRequest)
		}
	}()
	err := dst.deliver(tc)
	if err == nil {
		reason = "finished"
	}
	return done(tc, err, nil)
}

func (dst *reader) deliver(tc *node.TalkConn) error {
	var sub *hub.Subscription
	select {
	case <-dst.ctx.Done():
		return context.Cause(dst.ctx)
	case sub = <-dst.start:
	}
	for {
		select {
		case <-dst.ctx.Done():
			return context.Cause(dst.ctx)
		case f, ok := <-sub.C():
			if err := context.Cause(dst.ctx); err != nil {
				return err
			}
			if !ok {
				if sub.Err() != nil {
					return node.ErrLimit
				}
				return nil
			}
			write, cancel := context.WithTimeout(dst.ctx, 5*time.Second)
			err := tc.SendFrame(write, f)
			cancel()
			if err != nil {
				return node.ErrOffline
			}
		}
	}
}

func (s *Server) publish(ctx context.Context, sc *node.ServerConn, p Permit) error {
	c := sc.Caller()
	s.mu.Lock()
	g := s.groups[c.Grant.IDs[0]]
	if g == nil || g.started || g.closing || g.ctx.Err() != nil || p.Process != nil && s.Processor == nil || p.Process == nil && !s.Relay {
		s.mu.Unlock()
		sc.Reject(node.ErrDenied)
		return node.ErrDenied
	}
	g.started = true
	g.timer.Stop()
	s.mu.Unlock()
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	unlink := context.AfterFunc(g.ctx, func() { stop(node.ErrOffline) })
	defer unlink()
	put := func(ctx context.Context, f contract.Frame) error {
		if cause := context.Cause(live); cause != nil {
			return cause
		}
		if g.ctx.Err() != nil || g.hub.Len() == 0 {
			return node.ErrOffline
		}
		if !validFrame(p.Topic.Info, f) {
			return node.ErrBadRequest
		}
		return g.hub.Put(ctx, f)
	}
	tc := sc.Talk()
	var err error
	var usage *contract.Usage
	if p.Process == nil {
		if err = welcome(live, sc); err == nil {
			err = relay(live, tc, put)
		}
	} else {
		usage, err = s.Processor.ServeFlow(live, sc, p, put)
	}
	s.mu.Lock()
	g.closing = true
	if err != nil {
		s.abort(g, "offline")
	} else {
		g.hub.Close()
	}
	s.mu.Unlock()
	if err == nil {
		// 收端读完末帧并回传结束后才向发布方确认完成。
		select {
		case <-g.ctx.Done():
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
	}
	return done(tc, err, usage)
}

func relay(ctx context.Context, tc *node.TalkConn, put func(context.Context, contract.Frame) error) error {
	result := make(chan error, 1)
	go func() {
		for {
			m, err := tc.Recv(context.Background())
			switch {
			case err != nil:
				result <- node.ErrClosed
				return
			case m.End:
				result <- nil
				return
			case m.Frame == nil:
				result <- node.ErrBadRequest
				return
			}
			if err := put(ctx, *m.Frame); err != nil {
				result <- err
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case err := <-result:
		return err
	}
}

func validFrame(info routing.Info, f contract.Frame) bool {
	if len(f.Data) == 0 || f.Kind != kind(info) {
		return false
	}
	switch info.Kind {
	case routing.Text:
		return f.Codec == contract.CodecText && utf8.Valid(f.Data)
	case routing.Image:
		return f.Codec == contract.CodecPNG
	case routing.Voice:
		return f.Codec == contract.CodecOpus || f.Codec == contract.CodecPCM16 && len(f.Data)%2 == 0
	case routing.Captions:
		var c contract.Caption
		d := json.NewDecoder(bytes.NewReader(f.Data))
		d.DisallowUnknownFields()
		return f.Codec == contract.CodecCaption && utf8.Valid(f.Data) && d.Decode(&c) == nil && d.Decode(new(any)) == io.EOF && c.Role == contract.CaptionTarget && strings.TrimSpace(c.ID) != ""
	}
	return false
}

// Link 一端只做发布或只做接收。接收端先 Open，再发出相应需求。
// 发布端等首个 Ready 后 Open 一次。通过其他凭证无法订阅未获准的输出。
type Link struct {
	conn   *node.TalkConn
	info   routing.Info
	sender bool
}

func Open(ctx context.Context, c stream.Conn, o node.DialOptions) (*Link, error) {
	p, err := Authorized(o)
	if err != nil || p.Process != nil {
		c.Close()
		if err != nil {
			return nil, err
		}
		return nil, stream.ErrForbidden
	}
	call, err := node.Open(ctx, c, o, node.Request{Op: node.OpFlow})
	if err != nil {
		return nil, err
	}
	return &Link{conn: call.Talk(), info: p.Topic.Info, sender: o.Identity.ID() == p.Topic.Source.Origin}, nil
}
func (l *Link) Send(ctx context.Context, f contract.Frame) error {
	if !l.sender {
		return stream.ErrForbidden
	}
	if !validFrame(l.info, f) {
		return node.ErrBadRequest
	}
	return l.conn.SendFrame(ctx, f)
}
func (l *Link) Recv(ctx context.Context) (contract.Frame, error) {
	m, err := l.conn.Recv(ctx)
	if err != nil {
		return contract.Frame{}, err
	}
	if m.Done {
		if m.Err != nil {
			return contract.Frame{}, m.Err
		}
		return contract.Frame{}, io.EOF
	}
	if l.sender || m.Frame == nil || !validFrame(l.info, *m.Frame) {
		return contract.Frame{}, node.ErrBadRequest
	}
	return *m.Frame, nil
}
func (l *Link) End(ctx context.Context) error {
	if !l.sender {
		return stream.ErrForbidden
	}
	return l.conn.SendEnd(ctx)
}
func (l *Link) Close() error { return l.conn.Close() }
