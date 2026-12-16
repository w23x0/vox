package flowgw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	match  *match // 获选时写一次，经 start 同步给交付端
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
	delivered        bool // 至少一条下行已正常写完
	timer            *time.Timer
}

func (s *Server) activate(r *match) (bool, bool) {
	if r.up == nil {
		return false, true
	}
	dst := r.down
	if dst == nil || dst.ctx.Err() != nil || dst.match != r || s.readers[dst.key] != dst ||
		!s.authorized(r.a.caller, r.up) || !s.authorized(dst.caller, dst.caller.Grant) {
		return false, false
	}
	id := r.up.IDs[0]
	g := s.groups[id]
	shared := g != nil
	if shared && (g.prefix != r.prefix || g.closing || g.ctx.Err() != nil) {
		return false, false
	}
	p, err := permit(r.up)
	if err != nil {
		return false, false
	}
	if p.Process != nil {
		if s.Processor == nil {
			return false, false
		}
		// 共享已有调用不再申请额度，但从提案到确认期间模型授权仍可能失效。
		if _, limit, err := s.Processor.Inspect(p, id); err != nil || limit && (!shared || !g.started) {
			return false, false
		}
	}
	if !shared {
		ctx, stop := context.WithCancelCause(context.Background())
		g = &group{id: id, prefix: r.prefix, hub: hub.New(), ctx: ctx, stop: stop, listeners: make(map[*match]*hub.Subscription)}
		if s.groups == nil {
			s.groups = make(map[stream.TokenID]*group)
		}
		s.groups[id] = g
		s.waitForUpload(g, r.a.caller, r.up)
	}
	sub := g.hub.Subscribe(queue.Reliable, 32)
	g.listeners[r] = sub
	r.group = g
	dst.start <- sub
	return shared, true
}

// Ready 后、上行接入前，nodegw.Recheck 还看不到这张凭证。
// 双方都已确认，静默或暂停不等于离线。上行凭证到期、撤权或任一必需连接
// 断开时释放，加入共享不延长凭证期限。等首帧期间不占用模型额度。
func (s *Server) waitForUpload(g *group, caller node.Caller, grant *stream.Grant) {
	deadline := grant.NotAfter
	wait := time.Until(deadline)
	if s.Check != nil {
		wait = min(wait, 500*time.Millisecond)
	}
	g.timer = time.AfterFunc(wait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.groups[g.id] != g || g.started {
			return
		}
		if !time.Now().Before(deadline) || !s.authorized(caller, grant) {
			s.abort(g, "offline")
			return
		}
		g.timer.Reset(min(wait, time.Until(deadline)))
	})
}

func (s *Server) detach(r *match) {
	// 发出 Ended 前释放端口，不等旧连接写完结束消息。
	if dst := r.down; dst != nil && dst.match == r {
		delete(s.readers, dst.key)
		dst.stop(node.ErrOffline)
	}
	g := r.group
	if g == nil {
		return
	}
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
	if err := welcome(live, sc); err != nil {
		s.unlisten(dst, err)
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
		// 成功回执写完前仍可撤权。只有写入被取消时才改发断开原因。
		write, cancel := context.WithTimeout(live, time.Second)
		err = tc.SendDone(write, nil, nil)
		cancel()
		if err == nil || !errors.Is(err, live.Err()) {
			s.unlisten(dst, err)
			return err
		}
		err = context.Cause(live)
	}
	// 断线或撤权立即释放需求，错误回执可能还要等对端读取。
	s.unlisten(dst, err)
	return done(tc, err, nil)
}

func (s *Server) unlisten(dst *reader, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readers[dst.key] != dst {
		return
	}
	switch {
	case dst.match == nil:
		delete(s.readers, dst.key)
	case err != nil:
		s.end(dst.match, "offline")
	default:
		dst.match.group.delivered = true
		s.end(dst.match, "finished")
	}
}

func (dst *reader) deliver(tc *node.TalkConn) error {
	var sub *hub.Subscription
	select {
	case <-dst.ctx.Done():
		return context.Cause(dst.ctx)
	case sub = <-dst.start:
	}
	r := dst.match
	for {
		select {
		case <-dst.ctx.Done():
			return context.Cause(dst.ctx)
		case f, ok := <-sub.C():
			if err := context.Cause(dst.ctx); err != nil {
				return err
			}
			// Recheck 已取消成员连接时，控制协程可能尚未执行 detach。
			if r.a.ctx.Err() != nil || r.b.ctx.Err() != nil {
				return node.ErrOffline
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
				if cause := context.Cause(dst.ctx); cause != nil {
					return cause
				}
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
	abort := func() {
		s.mu.Lock()
		s.abort(g, "offline")
		s.mu.Unlock()
	}
	if p.Process == nil {
		if err = welcome(live, sc); err == nil {
			err = relay(live, tc, put)
		}
	} else {
		// 上行撤权时立即释放下行，处理器可能还在等待最终用量。
		unwatch := context.AfterFunc(live, abort)
		usage, err = s.Processor.ServeFlow(live, sc, p, put)
		unwatch()
	}
	// Processor 可能只返回 ctx.Err()。还原撤权或最后一条下行离开的原因，
	// 保留处理本身给出的限额和模型错误。
	if cause := context.Cause(live); cause != nil && (err == nil || errors.Is(err, live.Err())) {
		err = cause
	}
	if err == nil {
		s.mu.Lock()
		g.closing = true
		g.hub.Close()
		s.mu.Unlock()
		// 末帧还在下行队列里时，上行仍受撤权约束。
		select {
		case <-g.ctx.Done():
		case <-ctx.Done():
		}
		if err = context.Cause(ctx); err == nil && !g.delivered {
			err = node.ErrOffline
		}
	}
	if err != nil {
		abort()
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
