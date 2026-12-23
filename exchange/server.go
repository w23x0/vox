package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Server 是一个节点上的全部会话。接法：nodegw.Server 的 Enter、Session、Flow 分别用
// ServeEnter、ServeSession、ServeFlow。同一会话的成员互相看得到。
type Server struct {
	// Identity 签发凭证，和节点入口用同一个。
	Identity *stream.Identity
	// Enter 根据插件交来的东西（登录结果、邀请、口令……）认人。device 已证明是那台设备。
	// 尝试次数由服务自己限制。
	Enter func(ctx context.Context, device string, credential json.RawMessage) (Admission, error)
	// Allow 决定一份内容给不给、能怎么走。nil 表示同一会话里都给，只中转。
	// 每次有人要、开始前和 Recheck 时都会问。在锁内调用，不能阻塞，也不能回调 Server。
	Allow func(Ask) (Access, bool)
	// Processor 执行 Access.Process，不提供处理时为 nil。
	Processor Processor

	mu      sync.Mutex
	members map[seat]*member
	matches map[string]*match
	groups  map[string]*group
}

// Admission 是认出来以后的结果。
type Admission struct {
	Ticket
	Until time.Time
}

// Ask 是 To 想要 From 的一份内容。
type Ask struct {
	Session  string
	From, To string
	Track    string
	Info     routing.Info
}

// Job 是一次处理：把 From 的原声等按 Process 变成 Output。
type Job struct {
	From    string
	Process Process
	Output  routing.Info
}

// Processor 由部署方提供。
type Processor interface {
	// Inspect 只查能不能做，不发起调用。rate 是要的采样率，输入不是声音时为 0。
	// 名额用完时返回 node.ErrLimit。
	Inspect(Job) (rate int, elapsed routing.Timing, err error)
	// Serve 握手、处理一次，把结果交给 put。出错的原因只告诉上传的一方。
	Serve(ctx context.Context, sc *node.ServerConn, job Job, put func(context.Context, contract.Frame) error) (*contract.Usage, error)
}

type seat struct{ session, id string }

type member struct {
	seat
	name    string
	have    []Have
	until   time.Time
	ctx     context.Context
	stop    context.CancelCauseFunc
	out     chan message
	matches map[string]*match
}

func (m *member) peer() Peer { return Peer{ID: m.id, Name: m.name, Have: m.have} }

// emit 不等慢的成员。消息积压说明他已经跟不上，断开后重来。
func (m *member) emit(msg message) {
	select {
	case m.out <- msg:
	default:
		m.stop(node.ErrLimit)
	}
}

// match 是一份正在要或正在给的内容。a 给 b。
type match struct {
	id      string
	a, b    *member
	want    Want
	access  Access
	direct  bool // b 能直连
	signals int
	road    Road // 空表示 a 还没答应
	group   *group
	down    context.CancelCauseFunc // b 的数据连接，接上后才有
	timer   *time.Timer
}

// attachWithin 是给的一方选好路以后，等接收方接上的时间。人在考虑给不给时不限时。
const attachWithin = 15 * time.Second

// ServeEnter 问服务这是谁，回一张会话凭证。
func (s *Server) ServeEnter(ctx context.Context, sc *node.ServerConn) error {
	defer sc.Close()
	if s.Enter == nil {
		sc.Reject(stream.ErrForbidden)
		return stream.ErrForbidden
	}
	id := sc.Caller().ID
	a, err := s.Enter(ctx, id, sc.Request().Params)
	var token string
	if err == nil {
		token, err = a.Issue(s.Identity, id, a.Until)
	}
	if err != nil {
		// 具体原因留在服务端，不告诉还没认出来的人。
		sc.Reject(node.ErrDenied)
		return err
	}
	reply, _ := json.Marshal(token)
	return sc.Welcome(ctx, node.Welcome{Talk: reply})
}

// ServeSession 接一位成员的会话连接。同一台设备再连时，新的接替旧的。
func (s *Server) ServeSession(ctx context.Context, sc *node.ServerConn) error {
	c := sc.Caller()
	t, err := ticketOf(c.Grant)
	if err != nil {
		sc.Reject(err)
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	m := &member{seat: seat{t.Session, c.ID}, name: t.Name, until: c.Grant.NotAfter, ctx: ctx, stop: stop,
		out: make(chan message, 64), matches: make(map[string]*match)}
	s.mu.Lock()
	if old := s.members[m.seat]; old != nil {
		s.remove(old)
		old.stop(node.ErrClosed)
	}
	if s.members == nil {
		s.members, s.matches, s.groups = make(map[seat]*member), make(map[string]*match), make(map[string]*group)
	}
	err = s.introduce(m)
	if err == nil {
		s.members[m.seat] = m
	}
	s.mu.Unlock()
	if err != nil {
		sc.Reject(err)
		return err
	}
	defer sc.Close()
	defer func() {
		s.mu.Lock()
		s.remove(m)
		s.mu.Unlock()
	}()
	if err := welcome(ctx, sc); err != nil {
		return err
	}
	conn := sc.Talk()
	go func() {
		for {
			msg, err := read(context.Background(), conn)
			if err != nil {
				if !errors.Is(err, node.ErrBadRequest) {
					err = node.ErrClosed
				}
				stop(err)
				return
			}
			s.mu.Lock()
			if s.members[m.seat] == m && ctx.Err() == nil {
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
			err := context.Cause(ctx)
			// 先停掉他涉及的内容，再告诉他原因。
			s.mu.Lock()
			s.remove(m)
			s.mu.Unlock()
			_ = done(conn, err, nil)
			return err
		case msg := <-m.out:
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := write(wait, conn, msg)
			cancel()
			if err != nil && ctx.Err() == nil {
				return err
			}
		}
	}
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

// ---- 以下都在 s.mu 内

func (s *Server) others(m *member) []*member {
	var out []*member
	for key, o := range s.members {
		if key.session == m.session && key.id != m.id {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b *member) int { return strings.Compare(a.id, b.id) })
	return out
}

// introduce 让 m 和其他人互相看见。完整名单要能装进一条消息，装不下就是会话满了。
func (s *Server) introduce(m *member) error {
	others := s.others(m)
	peers := make([]Peer, 0, len(others)+1)
	for _, o := range others {
		peers = append(peers, o.peer())
	}
	if _, err := encode(message{Op: opPresent, Peers: append(peers, m.peer())}); err != nil {
		return node.ErrLimit
	}
	if s.members[m.seat] == nil && len(peers) > 0 {
		m.emit(message{Op: opPresent, Peers: peers})
	}
	for _, o := range others {
		o.emit(message{Op: opPresent, Peers: []Peer{m.peer()}})
	}
	return nil
}

func (s *Server) remove(m *member) {
	if s.members[m.seat] != m {
		return
	}
	delete(s.members, m.seat)
	for _, r := range m.matches {
		s.end(r, Offline)
	}
	for _, o := range s.others(m) {
		o.emit(message{Op: opLeft, Peers: []Peer{{ID: m.id}}})
	}
}

func (s *Server) handle(m *member, msg message) error {
	switch msg.Op {
	case opHave:
		if !validHave(msg.Have) {
			return node.ErrBadRequest
		}
		m.have = msg.Have
		if err := s.introduce(m); err != nil {
			return err
		}
		for _, r := range m.matches {
			if r.a == m && !gives(m.have, r.want) {
				s.end(r, Unavailable)
			}
		}
		return nil
	case opWant:
		return s.want(m, msg)
	}
	r := m.matches[msg.ID]
	if r == nil {
		// 正好撞上另一端离开，迟到的消息不影响其他内容。
		return nil
	}
	switch msg.Op {
	case opDrop:
		reason := Cancelled
		if msg.Reason == Unreachable {
			reason = Unreachable
		}
		s.end(r, reason)
	case opSignal:
		// 只替双方转交，看不懂也不留。
		if r.signals++; r.road != "" || !r.access.allows(Direct) || len(msg.Signal) == 0 || r.signals > 8 {
			return node.ErrBadRequest
		}
		to := r.a
		if m == r.a {
			to = r.b
		}
		to.emit(message{Op: opSignal, ID: r.id, Signal: msg.Signal})
	case opStart:
		return s.start(m, r, msg)
	case opFinish:
		if m != r.a || r.road != Direct {
			return node.ErrBadRequest
		}
		s.end(r, Finished)
	default:
		return node.ErrBadRequest
	}
	return nil
}

func (s *Server) want(b *member, msg message) error {
	w := msg.Want
	if w == nil || msg.ID == "" || !w.valid() || w.From == b.id || !msg.Delay.Valid() || s.matches[msg.ID] != nil {
		return node.ErrBadRequest
	}
	a := s.members[seat{b.session, w.From}]
	refuse := func(reason string) error {
		b.emit(message{Op: opEnded, ID: msg.ID, Reason: reason})
		return nil
	}
	if a == nil {
		return refuse(Offline)
	}
	if len(a.matches) >= maxOpen || len(b.matches) >= maxOpen {
		return refuse(Limited)
	}
	x, rate, elapsed, reason := s.allowed(a, b, *w)
	if reason != "" {
		return refuse(reason)
	}
	r := &match{id: msg.ID, a: a, b: b, want: *w, access: x, direct: msg.Direct}
	s.matches[r.id], a.matches[r.id], b.matches[r.id] = r, r, r
	a.emit(message{Op: opWanted, ID: r.id, Want: w, To: b.id, Access: &x, Direct: msg.Direct, Delay: msg.Delay, Rate: rate, Timing: elapsed})
	return nil
}

// allowed 问服务给不给。reason 为空表示给。
func (s *Server) allowed(a, b *member, w Want) (x Access, rate int, elapsed routing.Timing, reason string) {
	if !gives(a.have, w) {
		return x, 0, elapsed, Unavailable
	}
	x = Access{Relay: true}
	if s.Allow != nil {
		var ok bool
		if x, ok = s.Allow(Ask{Session: a.session, From: a.id, To: b.id, Track: w.Track, Info: w.Info}); !ok {
			return x, 0, elapsed, Denied
		}
	}
	if x.Process != nil {
		if s.Processor == nil || !x.Process.valid(w.Info) {
			return x, 0, elapsed, Unavailable
		}
		var err error
		rate, elapsed, err = s.Processor.Inspect(Job{From: a.id, Process: *x.Process, Output: w.Info})
		// 已经在处理的同一份可以多一个人收，不再占名额。
		if err != nil && !(errors.Is(err, node.ErrLimit) && s.running(a, w, x, nil) != nil) {
			if errors.Is(err, node.ErrLimit) {
				return x, 0, elapsed, Limited
			}
			return x, 0, elapsed, Unavailable
		}
	}
	if !x.allows(Relay) && !x.allows(Direct) {
		return x, 0, elapsed, Denied
	}
	return x, rate, elapsed, ""
}

func (s *Server) start(m *member, r *match, msg message) error {
	if m != r.a || r.road != "" || !r.access.allows(msg.Road) || !msg.Timing.Valid() || !validRate(r.input(), msg.Rate) || msg.Stream != "" && !name.MatchString(msg.Stream) {
		return node.ErrBadRequest
	}
	// 对方考虑期间规则可能变过，以现在的为准。
	if x, _, _, reason := s.allowed(r.a, r.b, r.want); reason != "" || !x.same(r.access) {
		if reason == "" {
			reason = Denied
		}
		s.end(r, reason)
		return nil
	}
	r.road = msg.Road
	open := message{Op: opOpen, ID: r.id, Road: r.road, Timing: msg.Timing}
	if r.access.Process == nil {
		open.Rate = msg.Rate
	}
	if r.road == Direct {
		r.b.emit(open)
		r.a.emit(message{Op: opGo, ID: r.id, Road: Direct})
		return nil
	}
	if err := s.join(r, msg.Stream); err != nil {
		return err
	}
	var err error
	if open.Token, err = issue(s.Identity, r.b.id, r.b.until, stream.RightFlow, "down/"+r.id); err != nil {
		return err
	}
	r.timer = time.AfterFunc(attachWithin, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.matches[r.id] == r && r.down == nil {
			s.end(r, Offline)
		}
	})
	r.b.emit(open)
	return nil
}

func (r *match) input() routing.Info {
	if r.access.Process != nil {
		return r.access.Process.Input
	}
	return r.want.Info
}

func (s *Server) end(r *match, reason string) {
	if s.matches[r.id] != r {
		return
	}
	delete(s.matches, r.id)
	delete(r.a.matches, r.id)
	delete(r.b.matches, r.id)
	if r.timer != nil {
		r.timer.Stop()
	}
	if r.down != nil && reason != Finished {
		r.down(reasonError(reason))
	}
	s.leave(r)
	msg := message{Op: opEnded, ID: r.id, Reason: reason}
	r.a.emit(msg)
	r.b.emit(msg)
}

func reasonError(reason string) error {
	switch reason {
	case Finished:
		return nil
	case Denied, Cancelled:
		return node.ErrDenied
	case Limited:
		return node.ErrLimit
	case Unavailable, Unreachable, Failed:
		return node.ErrNoRoute
	}
	return node.ErrOffline
}

// Recheck 在服务改了规则以后调用，重新问一遍每份内容，不再准许或换了走法的立即停下，
// 不影响其他内容。直连的内容不经过服务，靠双方收到通知后停下。
// 要把人请出去，用 nodegw.Server 的 Admit 和 Recheck。
func (s *Server) Recheck() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.matches {
		x, _, _, reason := s.allowed(r.a, r.b, r.want)
		if reason == "" && !x.same(r.access) {
			reason = Denied
		}
		if reason != "" {
			s.end(r, reason)
		}
	}
}
