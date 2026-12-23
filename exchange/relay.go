package exchange

import (
	"context"
	"errors"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// group 是一次上传。同一个人的同一份内容、同样的处理只传一次、只处理一次，几个人各收各的，
// 谁慢、谁走都不影响别人。最后一个人离开就停。
type group struct {
	id        string
	a         *member
	want      Want
	stream    string // 给的一方起的名字，不同就不是同一份
	process   *Process
	hub       *hub.Hub
	listeners map[*match]bool
	ctx       context.Context
	stop      context.CancelCauseFunc
	token     string
	uploading bool
	closing   bool // 已经传完，等收的人读完
	delivered bool // 至少一个人完整收完
}

// running 找正在进行、还能加入的同一份上传。stream 为 nil 时不论是哪一份。
func (s *Server) running(a *member, w Want, x Access, stream *string) *group {
	for _, g := range s.groups {
		if g.a == a && g.want == w && !g.closing && (stream == nil || g.stream == *stream) && (Access{Process: g.process}).same(Access{Process: x.Process}) {
			return g
		}
	}
	return nil
}

func (s *Server) join(r *match, label string) error {
	g := s.running(r.a, r.want, r.access, &label)
	if g == nil {
		g = &group{id: newID(), a: r.a, want: r.want, stream: label, process: r.access.Process, hub: hub.New(), listeners: make(map[*match]bool)}
		var err error
		if g.token, err = issue(s.Identity, r.a.id, r.a.until, stream.RightFlow, "up/"+g.id); err != nil {
			return err
		}
		g.ctx, g.stop = context.WithCancelCause(context.Background())
		s.groups[g.id] = g
	}
	g.listeners[r], r.group = true, g
	return nil
}

func (s *Server) leave(r *match) {
	g := r.group
	if g == nil || !g.listeners[r] {
		return
	}
	delete(g.listeners, r)
	if len(g.listeners) == 0 {
		delete(s.groups, g.id)
		g.hub.Close()
		g.stop(node.ErrOffline)
	}
}

func (s *Server) abort(g *group, reason string) {
	for r := range g.listeners {
		s.end(r, reason)
	}
}

// ServeFlow 接一条数据连接。凭证只对应一份内容的一个方向。
func (s *Server) ServeFlow(ctx context.Context, sc *node.ServerConn) error {
	defer sc.Close()
	switch use, id := purpose(sc.Caller().Grant); use {
	case "down":
		return s.download(ctx, sc, id)
	case "up":
		return s.upload(ctx, sc, id)
	}
	sc.Reject(stream.ErrForbidden)
	return stream.ErrForbidden
}

func (s *Server) download(ctx context.Context, sc *node.ServerConn, id string) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	s.mu.Lock()
	r := s.matches[id]
	if r == nil || r.b.id != sc.Caller().ID || r.group == nil || r.down != nil {
		s.mu.Unlock()
		sc.Reject(node.ErrOffline)
		return node.ErrOffline
	}
	g := r.group
	r.down = stop
	r.timer.Stop()
	sub := g.hub.Subscribe(queue.Reliable, queueSize)
	s.mu.Unlock()
	defer sub.Close()
	finish := func(reason string) {
		s.mu.Lock()
		if reason == Finished {
			g.delivered = true
		}
		s.end(r, reason)
		s.mu.Unlock()
	}
	if err := welcome(ctx, sc); err != nil {
		finish(Offline)
		return err
	}
	tc := sc.Talk()
	go func() {
		// 接收方只收不发，读到东西就是断开或不守约定。
		_, _ = tc.Recv(context.Background())
		stop(node.ErrClosed)
	}()
	s.mu.Lock()
	if s.matches[id] == r {
		r.a.emit(message{Op: opGo, ID: r.id, Road: Relay, Group: g.id, Token: g.token})
	}
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			err := context.Cause(ctx)
			finish(Offline)
			return done(tc, err, nil)
		case f, ok := <-sub.C():
			// 撤权和来帧同时发生时，撤权优先。
			if err := context.Cause(ctx); err != nil {
				finish(Offline)
				return done(tc, err, nil)
			}
			if !ok {
				if sub.Err() != nil {
					finish(Limited)
					return done(tc, node.ErrLimit, nil)
				}
				wait, cancel := context.WithTimeout(ctx, time.Second)
				err := tc.SendDone(wait, nil, nil)
				cancel()
				if err != nil {
					finish(Offline)
					return err
				}
				finish(Finished)
				return nil
			}
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := tc.SendFrame(wait, f)
			// 写超时会连带断开连接，所以先认超时，再看连接为什么断。
			late := errors.Is(wait.Err(), context.DeadlineExceeded) || sub.Err() != nil
			cancel()
			if err != nil {
				reason := Offline
				if late {
					reason, err = Limited, node.ErrLimit
				} else if cause := context.Cause(ctx); cause != nil {
					err = cause
				}
				finish(reason)
				return done(tc, err, nil)
			}
		}
	}
}

func (s *Server) upload(ctx context.Context, sc *node.ServerConn, id string) error {
	s.mu.Lock()
	g := s.groups[id]
	if g == nil || g.a.id != sc.Caller().ID || g.uploading {
		s.mu.Unlock()
		sc.Reject(node.ErrOffline)
		return node.ErrOffline
	}
	g.uploading = true
	s.mu.Unlock()
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	defer context.AfterFunc(g.ctx, func() { stop(context.Cause(g.ctx)) })()
	put := func(ctx context.Context, f contract.Frame) error {
		if cause := context.Cause(live); cause != nil {
			return cause
		}
		if !validFrame(g.want.Info, f) {
			return node.ErrBadRequest
		}
		return g.hub.Put(ctx, f)
	}
	tc := sc.Talk()
	var usage *contract.Usage
	var err error
	if g.process != nil {
		// 上传一断就放开收的人，处理器可能还在等最终用量。
		unwatch := context.AfterFunc(live, func() {
			s.mu.Lock()
			s.abort(g, Offline)
			s.mu.Unlock()
		})
		usage, err = s.Processor.Serve(live, sc, Job{From: g.a.id, Process: *g.process, Output: g.want.Info}, put)
		unwatch()
	} else if err = welcome(live, sc); err == nil {
		err = receive(live, tc, put)
	}
	// 处理器可能只返回 ctx.Err()，还原成真正的原因。
	if cause := context.Cause(live); cause != nil && (err == nil || errors.Is(err, live.Err())) {
		err = cause
	}
	if err == nil {
		s.mu.Lock()
		g.closing = true
		g.hub.Close()
		s.mu.Unlock()
		select {
		case <-g.ctx.Done(): // 最后一个人收完或离开
		case <-ctx.Done():
		}
		s.mu.Lock()
		delivered := g.delivered
		s.mu.Unlock()
		if err = context.Cause(ctx); err == nil && !delivered {
			err = node.ErrOffline
		}
	}
	if err != nil {
		reason := Offline
		switch {
		case errors.Is(err, node.ErrLimit):
			reason = Limited
		case g.process != nil && !errors.Is(err, node.ErrClosed) && !errors.Is(err, node.ErrOffline) && ctx.Err() == nil:
			reason = Failed
		}
		s.mu.Lock()
		s.abort(g, reason)
		s.mu.Unlock()
	}
	return done(tc, err, usage)
}

func receive(ctx context.Context, tc *node.TalkConn, put func(context.Context, contract.Frame) error) error {
	result := make(chan error, 1)
	go func() {
		for {
			m, err := tc.Recv(context.Background())
			switch {
			case err != nil:
				err = node.ErrClosed
			case m.End:
				result <- nil
				return
			case m.Frame == nil:
				err = node.ErrBadRequest
			default:
				err = put(ctx, *m.Frame)
			}
			if err != nil {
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
