package flowgw

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Processor 由部署方提供。Inspect 只查模型和限额，不发起调用。
// ServeFlow 负责握手确认具体输入、执行一次处理，把结果交给 publish。
type Processor interface {
	Inspect(Permit, stream.TokenID) (elapsed routing.Timing, limited bool, err error)
	ServeFlow(context.Context, *node.ServerConn, Permit, func(context.Context, contract.Frame) error) (*contract.Usage, error)
}

// Server 在一个节点内管理各自隔离的会话。零值只协商。Check 使用 nodegw.Server.Check。
type Server struct {
	Relay     bool
	Processor Processor
	Check     func(node.Caller, node.Request) error
	// Host 非 nil 时，名单和许可由它当场决定。预先签发的凭证照旧可用。
	Host *Host

	mu      sync.Mutex
	members map[seat]*member
	readers map[port]*reader
	groups  map[stream.TokenID]*group
}

type seat struct {
	session, id string
	scope       Scope
}

type member struct {
	key      seat
	who      Membership
	caller   node.Caller
	ctx      context.Context
	stop     context.CancelCauseFunc
	out      chan message
	requests map[string]*match
	resolve  Resolve
	pending  *message
	// 以下只用于 who.Live。
	tracks    []Track
	uplinks   map[uplink]string
	announced bool
}

// 每位成员只保留涉及自己的需求。响应一份需求不影响同一会话内的其他收发。
type match struct {
	id                   string
	a, b                 *member
	request              Request
	hash                 string
	acceptedA, acceptedB bool
	finishedA, finishedB bool
	live                 bool // 由 Host 当场准许，规则变了要重新问
	process              *Transform
	reserve              Reserve
	release              context.CancelFunc
	path                 routing.Path
	timer                *time.Timer
	up                   *stream.Grant
	candidates           map[string]*reader
	down                 *reader
	prefix               string
	group                *group
}

func (m *member) emit(msg message) {
	select {
	case m.out <- msg:
	default:
		m.stop(node.ErrLimit)
	}
}

// ServeSession 接 nodegw.Server.Session。网络读写不占用会话表的锁。
func (s *Server) ServeSession(ctx context.Context, sc *node.ServerConn) error {
	c := sc.Caller()
	who, err := membership(c.Grant)
	if err != nil {
		sc.Reject(err)
		return err
	}
	return s.serve(ctx, sc, who, Scope{}, nil)
}

func (s *Server) serve(ctx context.Context, sc *node.ServerConn, who Membership, scope Scope, resolve Resolve) error {
	c := sc.Caller()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	m := &member{key: seat{who.Session, c.ID, scope}, resolve: resolve, who: who, caller: c, ctx: ctx, stop: stop, out: make(chan message, 64), requests: make(map[string]*match)}
	s.mu.Lock()
	if s.members == nil {
		s.members = make(map[seat]*member)
	}
	if who.Live && s.Host == nil {
		s.mu.Unlock()
		sc.Reject(stream.ErrForbidden)
		return stream.ErrForbidden
	}
	if s.members[m.key] != nil {
		s.mu.Unlock()
		sc.Reject(node.ErrDenied)
		return node.ErrDenied
	}
	s.members[m.key] = m
	if who.Live {
		if err := s.arrive(m); err != nil {
			delete(s.members, m.key)
			s.mu.Unlock()
			sc.Reject(err)
			return err
		}
	}
	if resolve != nil && c.ID == scope.From {
		// 凭证只绑定一对端点时，允许订阅方先上线。
		if dst := s.members[seat{who.Session, scope.To, scope}]; dst != nil && dst.pending != nil {
			request := *dst.pending
			dst.pending = nil
			if err := s.handle(dst, request); err != nil {
				dst.stop(err)
			}
		}
	}
	s.mu.Unlock()
	defer sc.Close()
	var reply error
	defer func() {
		s.mu.Lock()
		present := s.members[m.key] == m
		if present {
			delete(s.members, m.key)
		}
		for _, r := range m.requests {
			s.end(r, "offline")
		}
		if present && who.Live {
			s.depart(m)
		}
		s.mu.Unlock()
		// 撤权时先停掉该成员的数据交付，再等控制连接写回原因。
		if reply != nil {
			_ = done(sc.Talk(), reply, nil)
		}
	}()
	handshake, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := sc.Welcome(handshake, node.Welcome{})
	cancel()
	if err != nil {
		return err
	}
	conn := sc.Talk()
	if resolve != nil {
		// 单次定向协商的两端都可能先到。限制空等时间，避免长期占用席位。
		expiry := time.AfterFunc(30*time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.members[m.key] == m && len(m.requests) == 0 {
				stop(context.DeadlineExceeded)
			}
		})
		defer expiry.Stop()
	}
	go func() {
		for {
			msg, err := read(context.Background(), conn)
			if err != nil {
				if errors.Is(err, node.ErrBadRequest) {
					stop(node.ErrBadRequest)
				} else {
					stop(node.ErrClosed)
				}
				return
			}
			s.mu.Lock()
			if ctx.Err() == nil && s.members[m.key] == m {
				err = s.handle(m, msg)
			}
			s.mu.Unlock()
			if err != nil {
				stop(err)
				return
			}
			if ctx.Err() != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			reply = context.Cause(ctx)
			return reply
		case msg := <-m.out:
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := send(wait, conn, msg)
			cancel()
			if err != nil {
				stop(err)
				return err
			}
			if resolve != nil && msg.Op == Ended {
				return nil
			}
		}
	}
}

// 以下操作均在 s.mu 内。只使用已验过的字段重建消息，不转发原始 JSON。
func (s *Server) handle(m *member, msg message) error {
	server := stream.EncodeID(m.caller.Grant.Addr.Owner)
	switch msg.Op {
	case "announce", "ask":
		if !m.who.Live {
			return stream.ErrForbidden
		}
		if msg.Op == "ask" {
			return s.ask(m, msg)
		}
		return s.announce(m, msg.Tracks)
	}
	r := m.requests[msg.ID]
	if msg.Op == "request" {
		if msg.Need == nil || r != nil || !msg.Need.validRequest(server, m.key.scope) {
			return node.ErrBadRequest
		}
		d := msg.Need.Demand
		if d.Receiver != m.key.id || d.Source.Session != m.key.session || !m.who.includes(d.Source.Origin) {
			return stream.ErrForbidden
		}
		if m.resolve != nil && (len(m.requests) != 0 || m.pending != nil) {
			return node.ErrDenied
		}
		a := s.members[seat{m.key.session, d.Source.Origin, m.key.scope}]
		if a == nil && m.resolve != nil {
			m.pending = &msg
			return nil
		}
		if a == nil || a.ctx.Err() != nil || !a.who.includes(m.key.id) {
			m.emit(message{Op: Ended, ID: msg.ID, Reason: "offline"})
			return nil
		}
		if a.requests[msg.ID] != nil || len(a.requests) >= 256 || len(m.requests) >= 256 {
			m.emit(message{Op: Ended, ID: msg.ID, Reason: "busy"})
			return nil
		}
		for _, other := range m.requests {
			if other.request.Demand == d {
				m.emit(message{Op: Ended, ID: msg.ID, Reason: "duplicate"})
				return nil
			}
		}
		r = &match{id: msg.ID, a: a, b: m, request: *msg.Need}
		requested := message{Op: Requested, ID: r.id, Demand: &d}
		if m.who.Live && a.who.Live {
			// 从 ask 到这里规则可能变过，以现在的为准。
			x, reason := s.allowed(a, m.key.id, topicOf(d))
			if reason != "" {
				m.emit(message{Op: Ended, ID: msg.ID, Reason: reason})
				return nil
			}
			var err error
			if requested.Token, err = s.uplink(a, topicOf(d), x); err != nil {
				return err
			}
			r.live, r.process = true, x.Process
		}
		// 接收端先登记再请求。迟到的 offer 不能借用同名端口后来接入的连接。
		if m.resolve == nil {
			r.candidates = make(map[string]*reader)
			for _, ch := range r.request.Receive.Channels {
				if ch.Peer == server {
					key := port{Topic{d.Source, ch.Info}, d.Receiver, ch.ID}
					r.candidates[ch.ID] = s.readers[key]
				}
			}
		}
		m.requests[r.id] = r
		a.requests[r.id] = r
		r.timer = time.AfterFunc(30*time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if r.a.requests[r.id] == r && !(r.acceptedA && r.acceptedB) {
				s.end(r, "timeout")
			}
		})
		a.emit(requested)
		return nil
	}
	// 正好撞上另一端离开时，迟到的确认或取消不应中断其他需求。
	if r == nil {
		if msg.Op == "cancel" && m.pending != nil && m.pending.ID == msg.ID {
			m.pending = nil
			m.emit(message{Op: Ended, ID: msg.ID, Reason: "cancelled"})
		}
		return nil
	}
	switch msg.Op {
	case "offer":
		if m != r.a || r.hash != "" || msg.Supply == nil {
			return node.ErrBadRequest
		}
		d, ok := bindSource(r.request.Demand, msg.Supply.Send)
		if !ok || !msg.Supply.Send.valid(d, server, true) {
			return node.ErrBadRequest
		}
		r.request.Demand = d
		if !r.request.valid(server) {
			s.end(r, "no_route")
			return nil
		}
		s.propose(r, *msg.Supply, server)
	case "accept":
		if r.hash == "" || msg.Vote != r.hash || m == r.a && r.acceptedA || m == r.b && r.acceptedB {
			s.end(r, "denied")
			return nil
		}
		if m == r.a {
			r.acceptedA = true
		} else {
			r.acceptedB = true
		}
		if r.acceptedA && r.acceptedB {
			r.timer.Stop()
			shared, ok := s.start(r)
			if !ok {
				s.end(r, "unavailable")
				return nil
			}
			r.b.emit(message{Op: Ready, ID: r.id, Vote: r.hash})
			r.a.emit(message{Op: Ready, ID: r.id, Vote: r.hash, Shared: shared})
		}
	case "finish":
		if !r.acceptedA || !r.acceptedB || r.group != nil {
			return node.ErrDenied
		}
		if m == r.a {
			r.finishedA = true
		} else {
			r.finishedB = true
		}
		if r.finishedA && r.finishedB {
			s.end(r, "finished")
		}
	case "cancel":
		s.end(r, "cancelled")
	default:
		return node.ErrBadRequest
	}
	return nil
}

func (s *Server) end(r *match, reason string) {
	s.complete(r, message{Op: Ended, ID: r.id, Reason: reason})
}

func (s *Server) complete(r *match, msg message) {
	if r.a.requests[r.id] != r {
		return
	}
	r.timer.Stop()
	delete(r.a.requests, r.id)
	delete(r.b.requests, r.id)
	if r.release != nil {
		r.release()
	}
	s.detach(r)
	if r.a.resolve != nil {
		// 同一对端点可以在收到结束通知后立即重新连接。
		delete(s.members, r.a.key)
		delete(s.members, r.b.key)
	}
	r.a.emit(msg)
	r.b.emit(msg)
}

func (s *Server) authorized(c node.Caller, g *stream.Grant) bool {
	now := time.Now()
	if g == nil || !now.Before(g.NotAfter) || now.Before(g.NotBefore) || stream.EncodeID(g.Holder) != c.ID {
		return false
	}
	c.Grant = g
	return s.Check == nil || s.Check(c, node.Request{Op: node.OpFlow}) == nil
}

func (s *Server) inspect(c node.Caller, token string, d routing.Demand, ch Channel) (*stream.Grant, Permit) {
	t, err := stream.ParseToken(token)
	if err != nil || !t.Sealed() {
		return nil, Permit{}
	}
	g, err := t.Verify(c.Grant.Addr, stream.RightFlow, stream.VerifyOptions{})
	if err != nil || !s.authorized(c, g) {
		return nil, Permit{}
	}
	p, err := permit(g)
	if err != nil || !p.matches(d, ch) {
		return nil, Permit{}
	}
	return g, p
}

func (s *Server) resources(r *match, supply Supply, server string) (Service, map[string]*stream.Grant) {
	d := r.request.Demand
	svc := Service{ID: server, Outputs: make(map[string]routing.Info), Models: make(map[string]routing.Model)}
	rights := make(map[string]*stream.Grant)
	for _, ch := range supply.Send.Channels {
		if ch.Peer != server {
			continue
		}
		g, p := s.inspect(r.a.caller, supply.Tokens[ch.ID], d, ch)
		if g == nil {
			continue
		}
		if x := p.Process; x != nil {
			if s.Processor == nil {
				continue
			}
			elapsed, limit, err := s.Processor.Inspect(p, g.IDs[0])
			if err != nil {
				continue
			}
			// 正在处理的同一份输出可接入新收端，不再申请并发名额或扣费。
			if live := s.groups[g.IDs[0]]; live != nil && live.started && !live.closing {
				limit = false
			}
			svc.Models[ch.ID] = routing.Model{At: server, Name: x.Model, Payment: x.Payment, Via: ch.ID, Input: x.Input, Output: p.Topic.Info, Available: true, Authorized: true, Elapsed: elapsed, AtLimit: limit}
		} else if !s.Relay {
			continue
		}
		svc.Outputs[ch.ID] = p.Topic.Info
		rights[ch.ID] = g
	}
	for _, ch := range r.request.Receive.Channels {
		dst := r.candidates[ch.ID]
		if dst != nil && s.readers[dst.key] == dst && dst.ctx.Err() == nil && dst.match == nil &&
			s.authorized(dst.caller, dst.caller.Grant) {
			svc.Subscriptions = append(svc.Subscriptions, ch.ID)
		}
	}
	return svc, rights
}

func (s *Server) start(r *match) (bool, bool) {
	if r.a.ctx.Err() != nil || r.b.ctx.Err() != nil {
		return false, false
	}
	if r.reserve == nil {
		return s.activate(r)
	}
	ctx, release := context.WithCancel(r.a.ctx)
	r.release = release
	lost := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.end(r, "offline")
	}
	err := r.reserve(ctx, r.path, lost)
	r.reserve = nil
	return false, err == nil
}

func (s *Server) propose(r *match, supply Supply, server string) {
	var svc Service
	var rights map[string]*stream.Grant
	if r.a.resolve != nil {
		var err error
		svc, r.reserve, err = r.a.resolve(r.a.caller, r.request, supply)
		if err != nil || r.reserve == nil || svc.ID != server {
			s.end(r, "denied")
			return
		}
	} else {
		svc, rights = s.resources(r, supply, server)
	}
	p := Proposal{Request: r.request, Send: supply.Send, Service: svc}
	decision, err := p.Decision()
	if errors.Is(err, routing.ErrNoRoute) {
		msg := message{Op: Ended, ID: r.id, Reason: "no_route", Proposal: &p}
		if _, err := encodeControl(msg); err == nil {
			s.complete(r, msg)
			return
		}
	}
	if err != nil {
		s.end(r, "no_route")
		return
	}
	path := decision.Paths[decision.Index].Path
	r.path = path
	if r.reserve == nil {
		for i, step := range path.Steps {
			h, ok := step.(routing.Hop)
			if !ok {
				continue
			}
			if h.To == server {
				r.up = rights[h.ID]
			}
			if h.From == server {
				r.down = r.candidates[h.ID]
				// 相同起点、处理步骤和同一授权才能共享。接收端各自的下行和显示不参与。
				r.prefix = routing.Path{Input: path.Input, Steps: path.Steps[:i]}.ID()
			}
		}
		r.candidates = nil
		if (r.up == nil) != (r.down == nil) {
			s.end(r, "denied")
			return
		}
		if r.down != nil {
			// 等待双方确认时，获选的连接断开也要结束这项需求。
			r.down.match = r
		}
	}
	r.hash = digest(r.id, p, path)
	msg := message{Op: Proposed, ID: r.id, Proposal: &p}
	if _, err := encodeControl(msg); err != nil {
		s.end(r, "too_large")
		return
	}
	r.a.emit(msg)
	r.b.emit(msg)
}
