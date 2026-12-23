package exchange

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
)

// Dial 建一条到服务的连接。会话和每份正文各用一条。跨机时底层要保密（wss）。
type Dial func(ctx context.Context) (stream.Conn, error)

// Enter 把 credential 交给 server 这个节点上的服务，换回会话凭证。credential 是一个 JSON 值，
// 由服务和它的插件约定。凭证到期前可以反复使用，断线重连不用再进一次。
func Enter(ctx context.Context, dial Dial, id *stream.Identity, server string, credential json.RawMessage) (string, error) {
	c, err := dial(ctx)
	if err != nil {
		return "", err
	}
	call, err := node.Open(ctx, c, node.DialOptions{Identity: id, Server: server}, node.Request{Op: node.OpEnter, Params: credential})
	if err != nil {
		return "", err
	}
	defer call.Close()
	var token string
	if json.Unmarshal(call.Welcome.Talk, &token) != nil {
		return "", node.ErrBadRequest
	}
	return token, nil
}

// Options 是加入会话的配置。
type Options struct {
	Dial     Dial
	Identity *stream.Identity
	Token    string // Enter 换来的，或服务另行交给的会话凭证
	// Direct 非 nil 时愿意直连。对方会看到本机的网络地址，所以默认不开。
	Direct *streamrtc.Config
	// Delegate 是给服务签受限令牌用的本机模型，只在服务的处理要求用户自己付费时使用。
	Delegate engine.ProfileBinding
}

// Event 的种类。
type Kind string

const (
	Present Kind = "present" // Peers 在场，或他们能给的变了
	Left    Kind = "left"    // Peers 走了
	Wanted  Kind = "wanted"  // Peer 想要本机的 Want。用 Give 答应，用 Drop 拒绝
	Started Kind = "started" // 通了。给的一方用 Out 写，要的一方用 In 读
	Ended   Kind = "ended"   // 结束了，原因见 Reason
)

// Event 是会话里发生的一件事。
type Event struct {
	Kind  Kind
	Peers []Peer
	// 以下属于某一份内容。
	ID   string
	Want Want
	Peer string // 对方的设备 ID
	// Process 非空时，服务会先处理再给对方。答应之前要让用户知道用什么模型、谁付费。
	Process *Process
	// Rate 是声音的采样率。Wanted 时是服务的处理要求的，没有要求时为 0。
	Rate   int
	Road   Road
	Timing routing.Timing // 从原始信息产生到对方收到的估算，缺的部分为未知
	Why    string         // 给的一方选这条路的依据
	In     *In
	Out    *Out
	Reason string
}

// Source 说明给出的内容。
type Source struct {
	// Stream 由给的一方自己起名。几个人要一样的东西时，名字相同才是同一份，共用一个 Out；
	// 给他们的来源不同就起不同的名字，免得串了。
	Stream  string
	Rate    int            // 声音的采样率，其他内容为 0
	Elapsed routing.Timing // 到给出时已经花的时间，未知时留空
}

// Session 是一台设备在一场会话里的连接。方法可以并发调用，只能有一个 Recv 读者，
// 并且要一直读。
type Session struct {
	opt    Options
	server string
	ticket Ticket
	conn   *node.TalkConn
	delay  routing.Delay // 到服务的单程
	ctx    context.Context
	stop   context.CancelCauseFunc
	events chan Event

	mu     sync.Mutex
	flows  map[string]*flow
	outs   map[outKey]*Out
	direct directLinks
}

// flow 是本机正在要或正在给的一份。
type flow struct {
	id      string
	giving  bool
	want    Want
	peer    string
	access  Access
	direct  bool // 对方能直连
	delay   routing.Delay
	rate    int
	elapsed routing.Timing // 服务处理的耗时

	given  bool
	source Source
	road   Road
	timing routing.Timing
	why    string
	link   *node.TalkConn // 直连时已经接好的连接
	opened bool
	told   bool   // 收的一方已经报过 Started，或者已经接不上了
	ended  string // 收的一方还没报 Started 就结束了，先记下原因
	in     *In
	out    *Out
	ctx    context.Context
	stop   context.CancelFunc
	signal chan json.RawMessage
}

func (f *flow) input() routing.Info {
	if f.access.Process != nil {
		return f.access.Process.Input
	}
	return f.want.Info
}

func (f *flow) event(k Kind) Event {
	return Event{Kind: k, ID: f.id, Want: f.want, Peer: f.peer, Process: f.access.Process, Rate: f.rate, Road: f.road, Timing: f.timing, Why: f.why, In: f.in, Out: f.out}
}

// Join 进会话。ctx 结束时会话和它的全部内容一起结束。
func Join(ctx context.Context, o Options) (*Session, error) {
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		return nil, err
	}
	g, err := tok.Verify(tok.Addr(), stream.RightSession, stream.VerifyOptions{})
	if err != nil {
		return nil, err
	}
	t, err := TicketOf(g)
	if err != nil {
		return nil, err
	}
	c, err := o.Dial(ctx)
	if err != nil {
		return nil, err
	}
	call, err := node.Open(ctx, c, node.DialOptions{Identity: o.Identity, Token: o.Token}, node.Request{Op: node.OpSession})
	if err != nil {
		return nil, err
	}
	s := &Session{opt: o, server: stream.EncodeID(g.Addr.Owner), ticket: t, conn: call.Talk(), events: make(chan Event, 64),
		delay: half(call.HandshakeRTT()), flows: make(map[string]*flow), outs: make(map[outKey]*Out)}
	s.ctx, s.stop = context.WithCancelCause(ctx)
	s.direct.init()
	go s.run()
	return s, nil
}

func half(rtt time.Duration) routing.Delay {
	return routing.Delay{Duration: rtt / 2, Basis: routing.Estimated}
}

// ID 是本机的设备 ID。
func (s *Session) ID() string { return s.opt.Identity.ID() }

// Ticket 是服务认定的会话和名字。
func (s *Session) Ticket() Ticket { return s.ticket }

// Close 离开会话。
func (s *Session) Close() { s.stop(node.ErrClosed); _ = s.conn.Close() }

// Recv 取下一件事。会话结束后返回原因。
func (s *Session) Recv(ctx context.Context) (Event, error) {
	select {
	case e := <-s.events:
		return e, nil
	case <-ctx.Done():
		return Event{}, ctx.Err()
	case <-s.ctx.Done():
		return Event{}, context.Cause(s.ctx)
	}
}

func (s *Session) emit(e Event) {
	select {
	case s.events <- e:
	case <-s.ctx.Done():
	}
}

func (s *Session) send(ctx context.Context, m message) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return write(ctx, s.conn, m)
}

// Have 说明本机现在能给什么，替换之前的说明。正在给而不再列出的会停下。
func (s *Session) Have(ctx context.Context, have ...Have) error {
	if !validHave(have) {
		return node.ErrBadRequest
	}
	return s.send(ctx, message{Op: opHave, Have: have})
}

// Want 要一份内容，返回它的编号。先从 Present 看到对方有这份再要，不然会以 Unavailable 结束。
// 之后收到 Started 或 Ended。换语言就 Drop 旧的再要一份。
func (s *Session) Want(ctx context.Context, w Want) (string, error) {
	if !w.valid() || w.From == s.ID() {
		return "", node.ErrBadRequest
	}
	f := s.track(&flow{id: newID(), want: w, peer: w.From})
	if err := s.send(ctx, message{Op: opWant, ID: f.id, Want: &w, Direct: s.opt.Direct != nil, Delay: s.delay}); err != nil {
		s.forget(f.id)
		return "", err
	}
	return f.id, nil
}

// Give 答应给。选路和接通在后台进行，之后收到 Started 或 Ended。
func (s *Session) Give(id string, src Source) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flows[id]
	if f == nil || !f.giving || f.given {
		return node.ErrOffline
	}
	if src.Stream != "" && !name.MatchString(src.Stream) || !validRate(f.input(), src.Rate) || f.rate != 0 && src.Rate != f.rate || !src.Elapsed.Valid() {
		return node.ErrBadRequest
	}
	f.given, f.source, f.rate = true, src, src.Rate
	go s.depart(f)
	return nil
}

// Drop 不要了，或不给了。只影响这一份，双方都会收到 Ended。
func (s *Session) Drop(ctx context.Context, id string) error {
	s.mu.Lock()
	f := s.flows[id]
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	return s.send(ctx, message{Op: opDrop, ID: id})
}

func (s *Session) track(f *flow) *flow {
	f.ctx, f.stop = context.WithCancel(s.ctx)
	f.signal = make(chan json.RawMessage, 8)
	s.mu.Lock()
	s.flows[f.id] = f
	s.mu.Unlock()
	return f
}

func (s *Session) forget(id string) *flow {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flows[id]
	delete(s.flows, id)
	if f != nil {
		f.stop()
	}
	return f
}

func (s *Session) run() {
	var err error
	for err == nil {
		var m message
		if m, err = read(s.ctx, s.conn); err == nil {
			err = s.handle(m)
		}
	}
	if cause := context.Cause(s.ctx); cause != nil {
		err = cause
	}
	s.stop(err)
	_ = s.conn.Close()
	s.mu.Lock()
	flows := s.flows
	s.flows = make(map[string]*flow)
	s.mu.Unlock()
	for _, f := range flows {
		s.finish(f, Offline)
	}
	s.direct.close()
}

func (s *Session) handle(m message) error {
	switch m.Op {
	case opPresent, opLeft:
		if len(m.Peers) == 0 || slices.ContainsFunc(m.Peers, func(p Peer) bool { return !machine(p.ID) || !validLabel(p.Name) || !validHave(p.Have) }) {
			return node.ErrBadRequest
		}
		k := Present
		if m.Op == opLeft {
			k = Left
			for _, p := range m.Peers {
				s.direct.drop(p.ID)
			}
		}
		s.emit(Event{Kind: k, Peers: m.Peers})
		return nil
	case opWanted:
		if m.ID == "" || m.Want == nil || !m.Want.valid() || m.Want.From != s.ID() || !machine(m.To) || m.Access == nil || !m.Delay.Valid() || !m.Timing.Valid() {
			return node.ErrBadRequest
		}
		if p := m.Access.Process; p != nil && !p.valid(m.Want.Info) {
			return node.ErrBadRequest
		}
		f := &flow{id: m.ID, giving: true, want: *m.Want, peer: m.To, access: *m.Access, direct: m.Direct, delay: m.Delay, rate: m.Rate, elapsed: m.Timing}
		s.emit(s.track(f).event(Wanted))
		return nil
	}
	s.mu.Lock()
	f := s.flows[m.ID]
	s.mu.Unlock()
	if f == nil {
		return nil // 本机刚放弃，迟到的消息
	}
	switch m.Op {
	case opSignal:
		if !f.giving {
			go s.answer(f, m.Signal)
			return nil
		}
		select {
		case f.signal <- m.Signal:
		default:
		}
	case opOpen:
		if f.giving || f.opened || !m.Timing.Valid() || m.Rate != 0 && !validRate(f.want.Info, m.Rate) {
			return node.ErrBadRequest
		}
		s.mu.Lock()
		f.opened, f.road, f.timing, f.rate = true, m.Road, m.Timing, m.Rate
		unused := f.link
		if m.Road == Relay {
			f.link = nil // 试通了直连，但对方选了中转
		} else {
			unused = nil
		}
		s.mu.Unlock()
		if unused != nil {
			_ = unused.Close()
		}
		if m.Road == Relay {
			go s.download(f, m.Token)
		} else {
			s.arrived(f, nil)
		}
	case opGo:
		if !f.giving || f.out != nil {
			return node.ErrBadRequest
		}
		s.supply(f, m)
	case opEnded:
		s.mu.Lock()
		// 很短的内容，数据连接还没接好，对方就已经给完了。内容都在路上，等接好再报结束。
		// 正在报 Started 时也一样，免得顺序反了。
		wait := !f.giving && !f.told && (f.in != nil || f.opened && f.road == Relay && m.Reason == Finished)
		if wait {
			f.ended = m.Reason
		} else if !f.giving && f.in == nil && m.Reason == Finished {
			m.Reason = Offline // 对方给完了，但这边没接上，什么都没收到
		}
		s.mu.Unlock()
		if !wait {
			s.forget(f.id)
			s.finish(f, m.Reason)
		}
	default:
		return node.ErrBadRequest
	}
	return nil
}

// finish 收尾并通知。正常给完时，收的一方可能还有没读完的。
func (s *Session) finish(f *flow, reason string) {
	f.stop()
	s.mu.Lock()
	in, out, link := f.in, f.out, f.link
	e := f.event(Ended)
	s.mu.Unlock()
	if in != nil && reason != Finished {
		in.cut(reasonError(reason))
	}
	if in == nil && link != nil {
		_ = link.Close()
	}
	if out != nil {
		out.leave(f.id)
	}
	e.Reason = reason
	s.emit(e)
}

// abandon 在本机这边走不通时放弃，由服务通知双方。
func (s *Session) abandon(f *flow) {
	if f.ctx.Err() == nil {
		_ = s.send(s.ctx, message{Op: opDrop, ID: f.id, Reason: Unreachable})
	}
}

// depart 选路并告诉服务。只有给的一方知道自己的输入、付费和各条路的耗时，所以由它选。
func (s *Session) depart(f *flow) {
	var hops []routing.Hop
	in := f.input()
	if f.access.allows(Direct) && f.direct && s.opt.Direct != nil {
		if link, delay, err := s.reach(f); err == nil {
			s.mu.Lock()
			f.link = link
			s.mu.Unlock()
			hops = append(hops, routing.Hop{ID: string(Direct), From: s.ID(), To: f.peer, Only: in, Supports: in.Kind, Allowed: in.Kind, Delay: delay})
		}
	}
	src := routing.Source{Session: s.ticket.Session, Origin: s.ID(), Track: f.want.Track}
	net := routing.Network{Inputs: []routing.Input{{ID: f.want.Track, At: s.ID(), Source: src, Info: in, Elapsed: f.source.Elapsed}}}
	if f.access.allows(Relay) {
		hops = append(hops,
			routing.Hop{ID: "up", From: s.ID(), To: s.server, Only: in, Supports: in.Kind, Allowed: in.Kind, Delay: s.delay},
			routing.Hop{ID: "down", From: s.server, To: f.peer, Only: f.want.Info, Supports: f.want.Info.Kind, Allowed: f.want.Info.Kind, Delay: f.delay})
		if p := f.access.Process; p != nil {
			net.Models = []routing.Model{{At: s.server, Name: p.Model, Input: p.Input, Output: f.want.Info, Payment: p.Payment, Available: true, Authorized: true, Elapsed: f.elapsed}}
		}
	}
	net.Channels = hops
	d, err := net.Plan(routing.Demand{Source: src, Receiver: f.peer, Want: f.want.Info}, nil)
	if err != nil {
		s.abandon(f)
		return
	}
	best := d.Paths[d.Index]
	road := Relay
	if h, ok := best.Steps[0].(routing.Hop); ok && h.ID == string(Direct) {
		road = Direct
	}
	s.mu.Lock()
	f.road, f.timing, f.why = road, best.Timing, d.Reason
	unused := f.link
	if road == Relay {
		f.link = nil
	} else {
		unused = nil
	}
	s.mu.Unlock()
	if unused != nil {
		_ = unused.Close()
	}
	if err := s.send(f.ctx, message{Op: opStart, ID: f.id, Road: road, Timing: best.Timing, Rate: f.source.Rate, Stream: f.source.Stream}); err != nil {
		s.abandon(f)
	}
}

// ---- 收

// In 是收到的一份内容。
type In struct {
	info routing.Info
	conn *node.TalkConn
	ack  bool // 直连时由收的一方回执，给的一方才知道收完了
	mu   sync.Mutex
	err  error
}

func (s *Session) download(f *flow, token string) {
	c, err := s.opt.Dial(f.ctx)
	if err == nil {
		var call *node.ClientCall
		if call, err = node.Open(f.ctx, c, node.DialOptions{Identity: s.opt.Identity, Token: token}, node.Request{Op: node.OpFlow}); err == nil {
			s.arrived(f, call.Talk())
			return
		}
	}
	s.mu.Lock()
	f.told = true
	ended := f.ended != ""
	s.mu.Unlock()
	if ended { // 服务那边已经了结，只剩本机要收尾
		if s.forget(f.id) != nil {
			s.finish(f, Offline)
		}
		return
	}
	s.abandon(f)
}

// arrived 在服务通知和数据连接都到齐后才算通了，两者谁先到都可能。
func (s *Session) arrived(f *flow, conn *node.TalkConn) {
	s.mu.Lock()
	if conn != nil && f.link != nil {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	if conn != nil {
		f.link = conn
	}
	if f.ctx.Err() != nil || f.in != nil || !f.opened || f.link == nil {
		s.mu.Unlock()
		if conn != nil && f.ctx.Err() != nil {
			_ = conn.Close()
		}
		return
	}
	f.in = &In{info: f.want.Info, conn: f.link, ack: f.road == Direct}
	e := f.event(Started)
	s.mu.Unlock()
	s.emit(e)
	s.mu.Lock()
	f.told = true
	ended := f.ended
	s.mu.Unlock()
	if ended != "" && s.forget(f.id) != nil {
		s.finish(f, ended)
	}
}

// Recv 读下一帧。给完时返回 io.EOF，中途停下时返回原因。
func (in *In) Recv(ctx context.Context) (contract.Frame, error) {
	m, err := in.conn.Recv(ctx)
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.err != nil {
		return contract.Frame{}, in.err
	}
	switch {
	case err != nil:
		if ctx.Err() == nil {
			err = node.ErrOffline
		}
		return contract.Frame{}, err
	case m.End && in.ack, m.Done && m.Err == nil && !in.ack:
		in.err = io.EOF
		if in.ack {
			// 由给的一方收到回执后关，免得回执还没到就断了。
			_ = done(in.conn, nil, nil)
		} else {
			_ = in.conn.Close()
		}
		return contract.Frame{}, in.err
	case m.Done:
		in.err = m.Err
		return contract.Frame{}, in.err
	case m.Frame == nil || !validFrame(in.info, *m.Frame):
		in.err = node.ErrBadRequest
		_ = in.conn.Close()
		return contract.Frame{}, in.err
	}
	return *m.Frame, nil
}

func (in *In) cut(err error) {
	in.mu.Lock()
	if in.err == nil {
		in.err = err
	}
	in.mu.Unlock()
	_ = in.conn.Close()
}

// Close 释放连接。只想停这一份时用 Session.Drop。
func (in *In) Close() { in.cut(node.ErrClosed) }
