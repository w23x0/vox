package flowgw

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 名单和许可由服务当场决定的会话。成员只凭一张会话凭证进来，之后谁在场、能给什么、
// 能向谁要什么都在连着的时候变。有人要内容时服务当场签发收发凭证，经会话送到双方，
// 之后的协商、传送和检查与预先签发的完全一样。

// everyone 写在凭证里，表示名单不固定，由签发它的服务随时决定。
const everyone = "*"

const (
	peersID   = "peers" // 在场通知不属于任何一份需求
	maxTracks = 16
)

// Host 由具体的服务实现。账号、好友、邀请和房间都在它那边，这里只用它的结论。
type Host struct {
	// Identity 签发凭证，和节点入口用同一个。
	Identity *stream.Identity
	// Enter 根据插件交来的东西（登录结果、邀请、口令……）认人。device 已证明是那台设备。
	Enter func(ctx context.Context, device string, credential json.RawMessage) (Admission, error)
	// Allow 决定这份内容给不给，nil 表示同一会话里都给。每次有人要内容和 Recheck 时都会问。
	// 在会话锁内调用，不能阻塞，也不能回调 Server。
	Allow func(Ask) (Access, bool)
}

// Admission 是认出来以后的结果。
type Admission struct {
	Session string
	Name    string // 给其他成员看的名字
	Until   time.Time
}

// Ask 是 To 想要 From 的一份内容。
type Ask struct {
	From, To string
	Topic    Topic
}

// Access 是准许的方式。Process 为空时原样转发，否则由服务用指定模型处理后再给。
type Access struct {
	Process *Transform
}

// Track 是一位成员能给的一路内容。Info 的语言留空表示要什么语言都可以。
type Track struct {
	ID   string
	Info []routing.Info
}

// Peer 是在场的一位成员。
type Peer struct {
	ID     string
	Name   string  `json:",omitempty"`
	Tracks []Track `json:",omitempty"`
}

func (p Peer) valid() bool {
	return machine(p.ID) && validLabel(p.Name) && validTracks(p.Tracks)
}

func validLabel(s string) bool {
	return len(s) <= 200 && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control)
	}) < 0
}

func validTracks(tracks []Track) bool {
	seen := make(map[string]bool)
	for _, t := range tracks {
		if !name.MatchString(t.ID) || seen[t.ID] || len(t.Info) == 0 || len(t.Info) > maxTracks ||
			slices.ContainsFunc(t.Info, func(i routing.Info) bool { return kind(i) == 0 }) {
			return false
		}
		seen[t.ID] = true
	}
	return len(tracks) <= maxTracks
}

// gives 报告这些内容里有没有对方要的那份。
func gives(tracks []Track, t Topic) bool {
	if t.Source.Speaker != "" || t.Source.Utterance != "" {
		return false
	}
	return slices.ContainsFunc(tracks, func(have Track) bool {
		return have.ID == t.Source.Track && slices.ContainsFunc(have.Info, func(i routing.Info) bool {
			return i.Kind == t.Info.Kind && (i.Language == "" || i.Language == t.Info.Language)
		})
	})
}

// ---- 进入

// ServeEnter 接 nodegw.Server.Enter：问服务这是谁，回一张会话凭证。
func (h *Host) ServeEnter(ctx context.Context, sc *node.ServerConn) error {
	defer sc.Close()
	if h.Enter == nil {
		sc.Reject(stream.ErrForbidden)
		return stream.ErrForbidden
	}
	id := sc.Caller().ID
	a, err := h.Enter(ctx, id, sc.Request().Params)
	if err != nil {
		// 具体原因留在服务端，不告诉还没认出来的人。
		sc.Reject(node.ErrDenied)
		return err
	}
	tok, err := Membership{Session: a.Session, Name: a.Name, Live: true}.Issue(h.Identity, id, a.Until)
	if err != nil {
		sc.Reject(node.ErrDenied)
		return err
	}
	reply, err := json.Marshal(tok.String())
	if err != nil {
		return err
	}
	return sc.Welcome(ctx, node.Welcome{Talk: reply})
}

// Enter 把 credential 交给 server 这个节点上的服务，换回会话凭证，再用它 Join。
// 凭证到期前可以反复使用，断线重连不用再进一次。credential 是一个 JSON 值，由服务和它的插件约定。
func Enter(ctx context.Context, c stream.Conn, id *stream.Identity, server string, credential json.RawMessage) (node.DialOptions, error) {
	call, err := node.Open(ctx, c, node.DialOptions{Identity: id, Server: server}, node.Request{Op: node.OpEnter, Params: credential})
	if err != nil {
		return node.DialOptions{}, err
	}
	defer call.Close()
	o := node.DialOptions{Identity: id}
	if json.Unmarshal(call.Welcome.Talk, &o.Token) != nil {
		return node.DialOptions{}, node.ErrBadRequest
	}
	g, err := verify(o, stream.RightSession)
	if err != nil {
		return node.DialOptions{}, err
	}
	if m, err := membership(g); err != nil || !m.Live || stream.EncodeID(g.Addr.Owner) != server {
		return node.DialOptions{}, stream.ErrForbidden
	}
	return o, nil
}

// ---- 服务端，以下均在 s.mu 内

// uplink 是已签发给来源方的上行。同一份内容、同样的处理只签一张，几个人要时才能共用一次上传。
type uplink struct {
	topic   Topic
	process Transform
}

func (m *member) peer() Peer { return Peer{ID: m.key.id, Name: m.who.Name, Tracks: m.tracks} }

func (s *Server) others(m *member) []*member {
	var out []*member
	for key, other := range s.members {
		if key.session == m.key.session && other != m && other.who.Live && other.ctx.Err() == nil {
			out = append(out, other)
		}
	}
	slices.SortFunc(out, func(a, b *member) int { return strings.Compare(a.key.id, b.key.id) })
	return out
}

// arrive 告诉大家来了谁，也告诉来的人有谁在。名单要能装进一条消息，装不下就是会话满了。
func (s *Server) arrive(m *member) error {
	others := s.others(m)
	roster := message{Op: Present, ID: peersID}
	for _, o := range others {
		roster.Peers = append(roster.Peers, o.peer())
	}
	full := roster
	full.Peers = append(slices.Clone(roster.Peers), m.peer())
	if _, err := encodeControl(full); err != nil {
		return node.ErrLimit
	}
	if len(roster.Peers) > 0 && !m.announced {
		m.emit(roster)
	}
	m.announced = true
	for _, o := range others {
		o.emit(message{Op: Present, ID: peersID, Peers: []Peer{m.peer()}})
	}
	return nil
}

func (s *Server) depart(m *member) {
	for _, o := range s.others(m) {
		o.emit(message{Op: Left, ID: peersID, Peers: []Peer{{ID: m.key.id}}})
	}
}

func (s *Server) announce(m *member, tracks []Track) error {
	if !validTracks(tracks) {
		return node.ErrBadRequest
	}
	m.tracks = tracks
	if err := s.arrive(m); err != nil {
		return err
	}
	// 不再提供的内容，正在收的也停下。
	for _, r := range m.requests {
		if r.live && r.a == m && !gives(tracks, topicOf(r.request.Demand)) {
			s.end(r, "unavailable")
		}
	}
	return nil
}

func topicOf(d routing.Demand) Topic { return Topic{Source: d.Source, Info: d.Want} }

// allowed 问服务给不给，返回空原因表示给。
func (s *Server) allowed(a *member, to string, t Topic) (Access, string) {
	if !gives(a.tracks, t) {
		return Access{}, "unavailable"
	}
	var x Access
	if s.Host.Allow != nil {
		var ok bool
		if x, ok = s.Host.Allow(Ask{From: a.key.id, To: to, Topic: t}); !ok {
			return Access{}, "denied"
		}
	}
	return x, ""
}

// ask 准许后把接收凭证送给要的人。他接好下行再正式提出需求，那时会再查一次。
func (s *Server) ask(m *member, msg message) error {
	d := msg.Demand
	if d == nil || !validSource(d.Source) || kind(d.Want) == 0 || d.Receiver != m.key.id || d.Source.Origin == m.key.id || d.Source.Session != m.key.session {
		return node.ErrBadRequest
	}
	a := s.members[seat{session: m.key.session, id: d.Source.Origin}]
	reason := "offline"
	if a != nil && a.who.Live && a.ctx.Err() == nil {
		_, reason = s.allowed(a, m.key.id, topicOf(*d))
	}
	if reason != "" {
		m.emit(message{Op: Ended, ID: msg.ID, Reason: reason})
		return nil
	}
	tok, err := Permit{Topic: topicOf(*d), Channel: "down"}.Issue(s.Host.Identity, m.key.id, m.caller.Grant.NotAfter)
	if err != nil {
		return err
	}
	m.emit(message{Op: Granted, ID: msg.ID, Demand: d, Token: tok.String()})
	return nil
}

func (s *Server) uplink(a *member, t Topic, x Access) (string, error) {
	key := uplink{topic: t}
	if x.Process != nil {
		key.process = *x.Process
	}
	if tok := a.uplinks[key]; tok != "" {
		return tok, nil
	}
	tok, err := Permit{Topic: t, Channel: "up", Audience: []string{everyone}, Process: x.Process}.Issue(s.Host.Identity, a.key.id, a.caller.Grant.NotAfter)
	if err != nil {
		return "", err
	}
	if a.uplinks == nil {
		a.uplinks = make(map[uplink]string)
	}
	a.uplinks[key] = tok.String()
	return a.uplinks[key], nil
}

// Recheck 在服务改了许可以后调用，重新问一遍正在进行的每份内容，不再准许或换了处理方式的立即停下，
// 不影响其他内容。要把人请出去，用 nodegw.Server 的 Admit 和 Recheck。
func (s *Server) Recheck() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.members {
		for _, r := range m.requests {
			if !r.live || r.a != m {
				continue
			}
			x, reason := s.allowed(m, r.b.key.id, topicOf(r.request.Demand))
			if reason == "" && !sameProcess(x.Process, r.process) {
				reason = "denied"
			}
			if reason != "" {
				s.end(r, reason)
			}
		}
	}
}

func sameProcess(a, b *Transform) bool { return a == b || a != nil && b != nil && *a == *b }

// ---- 客户端

// Announce 说明自己现在能给什么，替换之前的说明。
func (s *Session) Announce(ctx context.Context, tracks []Track) error {
	if !s.membership.Live {
		return stream.ErrForbidden
	}
	if !validTracks(tracks) {
		return node.ErrBadRequest
	}
	return send(ctx, s.conn, message{Op: "announce", ID: peersID, Tracks: tracks})
}

// Ask 向 from 要一份内容。准许后收到 Granted，用其中的 Endpoint.Request 正式提出；
// 不准许或对方不在时收到 Ended。换语言就撤掉旧的再要一份，不用重新连接。
func (s *Session) Ask(ctx context.Context, from, track string, want routing.Info) (string, error) {
	d := routing.Demand{Source: routing.Source{Session: s.membership.Session, Origin: from, Track: track}, Receiver: s.identity.ID(), Want: want}
	if !s.membership.Live || !validSource(d.Source) || kind(want) == 0 || from == d.Receiver {
		return "", stream.ErrForbidden
	}
	id := newID()
	s.mu.Lock()
	s.asks[id] = d
	s.mu.Unlock()
	if err := send(ctx, s.conn, message{Op: "ask", ID: id, Demand: &d}); err != nil {
		s.mu.Lock()
		delete(s.asks, id)
		s.mu.Unlock()
		return "", err
	}
	return id, nil
}

// issued 把服务当场签发的凭证变成端点，范围必须正好是说好的那一份。
func (s *Session) issued(token string, d routing.Demand, sending bool) (*Endpoint, error) {
	all, err := s.Endpoints(node.DialOptions{Identity: s.identity, Token: token})
	if err != nil {
		return nil, err
	}
	ep := all[0]
	if ep.Sending() != sending || ep.scope.Topic != topicOf(d) || sending && !ep.matches(d) {
		return nil, stream.ErrForbidden
	}
	return ep, nil
}

// receiveLive 处理不属于已有需求的消息。handled 为假时按普通需求处理。
func (s *Session) receiveLive(m message) (e Event, handled bool, err error) {
	e = Event{Kind: m.Op, ID: m.ID}
	switch m.Op {
	case Present, Left:
		if !s.membership.Live || len(m.Peers) == 0 || slices.ContainsFunc(m.Peers, func(p Peer) bool { return !p.valid() || p.ID == s.identity.ID() }) {
			return Event{}, true, stream.ErrForbidden
		}
		e.ID, e.Peers = "", m.Peers
		return e, true, nil
	case Granted, Ended:
		d, ok := s.asks[m.ID]
		if !ok {
			if m.Op == Granted {
				return Event{}, true, node.ErrBadRequest
			}
			return Event{}, false, nil
		}
		delete(s.asks, m.ID)
		e.Demand, e.Reason = d, m.Reason
		if m.Op == Granted {
			e.Endpoint, err = s.issued(m.Token, d, false)
			if err != nil {
				return Event{}, true, err
			}
		}
		return e, true, nil
	}
	return Event{}, false, nil
}
