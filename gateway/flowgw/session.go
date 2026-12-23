package flowgw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 会话协议只传声明和确认。数据凭证只在发给签发者的 offer 消息中出现。
const maxControl = 16 << 10
const (
	Requested = "requested"
	Proposed  = "proposed"
	Ready     = "ready"
	Ended     = "ended"

	// 以下只在名单由服务当场决定的会话里出现，见 Host。
	Present = "present" // 有人在场，或他能给的内容变了
	Left    = "left"
	Granted = "granted" // 准许了 Ask 要的内容
)

type message struct {
	Op       string
	ID       string
	Need     *Request        `json:",omitempty"`
	Supply   *Supply         `json:",omitempty"`
	Demand   *routing.Demand `json:",omitempty"`
	Proposal *Proposal       `json:",omitempty"`
	Vote     string          `json:",omitempty"`
	Reason   string          `json:",omitempty"`
	Shared   bool            `json:",omitempty"`
	Peers    []Peer          `json:",omitempty"`
	Tracks   []Track         `json:",omitempty"`
	Token    string          `json:",omitempty"` // 当场签发、只给收信人的收发凭证
}

func encodeControl(m message) (json.RawMessage, error) {
	b, err := json.Marshal(m)
	if err != nil || len(b) > maxControl {
		return nil, node.ErrBadRequest
	}
	return b, nil
}

func send(ctx context.Context, c *node.TalkConn, m message) error {
	b, err := encodeControl(m)
	if err != nil {
		return err
	}
	return c.SendJSON(ctx, b)
}

func read(ctx context.Context, c *node.TalkConn) (message, error) {
	m, err := c.Recv(ctx)
	if err != nil {
		return message{}, err
	}
	if m.Done {
		if m.Err != nil {
			return message{}, m.Err
		}
		return message{}, io.EOF
	}
	var out message
	if len(m.JSON) == 0 || len(m.JSON) > maxControl {
		return out, node.ErrBadRequest
	}
	d := json.NewDecoder(bytes.NewReader(m.JSON))
	d.DisallowUnknownFields()
	if d.Decode(&out) != nil || d.Decode(new(any)) != io.EOF || !name.MatchString(out.ID) {
		return message{}, node.ErrBadRequest
	}
	return out, nil
}

// Event 按需求 ID 区分，同一台机器可同时发布和接收。只有 Ready 表示获准执行。
// Shared 表示上行已由另一项需求建立或预留，来源方复用正在发送的流。
type Event struct {
	Kind, ID string
	Demand   routing.Demand
	Proposal *Proposal
	Path     routing.Path
	Shared   bool
	Reason   string // Ended 的原始原因码，不能当作可信文案展示。
	// 本机复算的选路依据，仅供展示，不参与授权。Proposed 附带耗时，
	// Ended 仅在核实 no_route 提案后给出失败原因。
	SelectionReason string
	Timing          routing.Timing
	// Present 和 Left 说的是哪几位。
	Peers []Peer
	// 服务当场签发的端点。Granted 时用它 Request，Requested 时用它 Offer。
	Endpoint *Endpoint
}

type localRequest struct {
	d                routing.Demand
	need             *Request
	offer            *Resources
	permits          map[string]Permit
	path             routing.Path
	hash             string
	accepted         bool
	ready, cancelled bool
}

// Session 是一台机器在一场协作中的控制连接。允许并发提交，只有一个 Recv 读者。
type Session struct {
	identity   *stream.Identity
	server     string
	membership Membership
	scope      Scope
	authorize  Authorize
	conn       *node.TalkConn
	unlink     func() bool
	mu         sync.Mutex
	requests   map[string]*localRequest
	asks       map[string]routing.Demand
	roundTrip  time.Duration
	estimate   atomic.Bool
}

// Join 只建立协商连接，不发送内容、不授予任何模型调用权限。
func Join(ctx context.Context, c stream.Conn, o node.DialOptions) (*Session, error) {
	g, err := verify(o, stream.RightSession)
	if err != nil {
		c.Close()
		return nil, err
	}
	m, err := membership(g)
	if err != nil {
		c.Close()
		return nil, err
	}
	return join(ctx, c, o, g, m, Scope{}, nil)
}

func join(ctx context.Context, c stream.Conn, o node.DialOptions, g *stream.Grant, m Membership, scope Scope, authorize Authorize) (*Session, error) {
	op := node.OpSession
	if authorize != nil {
		op = node.OpPlan
	}
	call, err := node.Open(ctx, c, o, node.Request{Op: op})
	if err != nil {
		return nil, err
	}
	s := &Session{identity: o.Identity, server: stream.EncodeID(g.Addr.Owner), membership: m, scope: scope, authorize: authorize, conn: call.Talk(), requests: make(map[string]*localRequest), asks: make(map[string]routing.Demand), roundTrip: call.HandshakeRTT()}
	s.unlink = context.AfterFunc(ctx, func() { s.conn.Close() })
	return s, nil
}
func (s *Session) Close() error { s.unlink(); return s.conn.Close() }

// EstimateTransport 仅在数据和协商经同一网络到达同一服务时启用。
// 此后以握手往返的一半补足本端缺失的单程耗时，直连和第三方通道不受影响。
func (s *Session) EstimateTransport() { s.estimate.Store(true) }

func (s *Session) resources(r Resources) Resources {
	r = copyResources(r)
	if s.estimate.Load() && s.roundTrip > 0 {
		for i, ch := range r.Channels {
			if ch.Peer == s.server && ch.Delay == (routing.Delay{}) {
				r.Channels[i].Delay = routing.Delay{Duration: s.roundTrip / 2, Basis: routing.Estimated}
			}
		}
	}
	return r
}

func copyResources(r Resources) Resources {
	return Resources{Inputs: slices.Clone(r.Inputs), Models: slices.Clone(r.Models), Channels: slices.Clone(r.Channels)}
}

func newID() string { return rand.Text() }

func (s *Session) Request(ctx context.Context, r Request) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	d := r.Demand
	if !r.validRequest(s.server, s.scope) || d.Source.Session != s.membership.Session || d.Receiver != s.identity.ID() || !s.membership.includes(d.Source.Origin) {
		return "", stream.ErrForbidden
	}
	id := newID()
	r.Receive = s.resources(r.Receive)
	r.Observed = maps.Clone(r.Observed)
	s.mu.Lock()
	s.requests[id] = &localRequest{d: d, need: &r}
	s.mu.Unlock()
	err := send(ctx, s.conn, message{Op: "request", ID: id, Need: &r})
	if err != nil {
		s.mu.Lock()
		delete(s.requests, id)
		s.mu.Unlock()
		return "", err
	}
	return id, nil
}

// Offer 只回应一项已收到的需求，发送前核对每条上行凭证的签发者、来源、受众和信息。
func (s *Session) Offer(ctx context.Context, id string, offer Supply) error {
	s.mu.Lock()
	r := s.requests[id]
	if r == nil || r.cancelled || r.need != nil || r.offer != nil {
		s.mu.Unlock()
		return node.ErrBadRequest
	}
	d, ok := bindSource(r.d, offer.Send)
	s.mu.Unlock()
	if !ok || !offer.Send.valid(d, s.server, true) {
		return node.ErrBadRequest
	}
	pub := s.resources(offer.Send)
	clean := Supply{Send: pub, Tokens: make(map[string]string)}
	permits := make(map[string]Permit)
	for _, ch := range pub.Channels {
		raw := offer.Tokens[ch.ID]
		if raw == "" || ch.Peer != s.server {
			continue
		}
		o := node.DialOptions{Identity: s.identity, Token: raw}
		var p Permit
		var err error
		if s.authorize != nil {
			p, err = s.authorize(o, d, ch)
		} else {
			g, verifyErr := verify(o, stream.RightFlow)
			if verifyErr != nil || stream.EncodeID(g.Addr.Owner) != s.server {
				return stream.ErrForbidden
			}
			p, err = permit(g)
		}
		if err != nil || !p.matches(d, ch) {
			return stream.ErrForbidden
		}
		clean.Tokens[ch.ID] = raw
		permits[ch.ID] = p
	}
	// 本地校验失败仍可修改后回应。开始写连接前须登记，避免漏掉立即到达的提案。
	b, err := encodeControl(message{Op: "offer", ID: id, Supply: &clean})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.requests[id] != r || r.cancelled || r.offer != nil {
		s.mu.Unlock()
		return node.ErrDenied
	}
	r.d = d
	r.offer = &pub
	r.permits = permits
	s.mu.Unlock()
	return s.conn.SendJSON(ctx, b)
}

func (p Permit) matches(d routing.Demand, ch Channel) bool {
	return p.Channel == ch.ID && p.Input() == ch.Info && p.Topic.Source == d.Source && p.reaches(d.Receiver)
}

// Accept 确认本机重算过的完整提案。调用之后仍需等 Ready。
func (s *Session) Accept(ctx context.Context, id string) error {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	r := s.requests[id]
	if r == nil || r.cancelled || r.hash == "" || r.accepted {
		s.mu.Unlock()
		return node.ErrDenied
	}
	r.accepted = true
	vote := r.hash
	s.mu.Unlock()
	return send(ctx, s.conn, message{Op: "accept", ID: id, Vote: vote})
}

// Finish 用于双方自行收发数据的订阅。双方都完成后通过 Ended 释放本次需求。
// 经过本服务的 flow 数据连接由实际交付结束，控制消息不能提前截断。
func (s *Session) Finish(ctx context.Context, id string) error {
	s.mu.Lock()
	r := s.requests[id]
	ok := r != nil && r.ready && !r.cancelled
	if ok && s.authorize == nil {
		ok = !slices.ContainsFunc(r.path.Steps, func(step routing.Step) bool {
			h, ok := step.(routing.Hop)
			return ok && h.To == s.server
		})
	}
	s.mu.Unlock()
	if !ok {
		return node.ErrDenied
	}
	return send(ctx, s.conn, message{Op: "finish", ID: id})
}

// Cancel 可拒绝提案或撤回已经确认的需求，不关闭会话里的其他订阅。
func (s *Session) Cancel(ctx context.Context, id string) error {
	if !name.MatchString(id) {
		return node.ErrBadRequest
	}
	s.mu.Lock()
	r := s.requests[id]
	if r != nil {
		r.cancelled = true
	}
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	return send(ctx, s.conn, message{Op: "cancel", ID: id})
}

func (r *localRequest) check(p Proposal) bool {
	d, ok := bindSource(r.d, p.Send)
	if !ok || p.Request.Demand != d {
		return false
	}
	if r.need != nil {
		need := *r.need
		need.Demand = d
		return reflect.DeepEqual(p.Request, need)
	}
	if r.offer == nil || !reflect.DeepEqual(p.Send, *r.offer) {
		return false
	}
	for id, output := range p.Service.Outputs {
		access, ok := r.permits[id]
		if !ok || access.Topic.Info != output {
			return false
		}
		m, processing := p.Service.Models[id]
		x := access.Process
		if processing != (x != nil) || processing && (x.Model != m.Name || x.Payment != m.Payment || x.Input != m.Input) {
			return false
		}
	}
	return true
}

func (s *Session) Recv(ctx context.Context) (Event, error) {
	for {
		m, err := read(ctx, s.conn)
		if err != nil {
			return Event{}, err
		}
		e, err := s.receive(m)
		if err != nil {
			_ = s.Close()
		}
		if err != nil || e.Kind != "" {
			return e, err
		}
	}
}

func (s *Session) receive(m message) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, handled, err := s.receiveLive(m); handled {
		return e, err
	}
	r := s.requests[m.ID]
	e := Event{Kind: m.Op, ID: m.ID}
	if m.Op == Requested {
		d := m.Demand
		if r != nil || d == nil || d.Source.Origin != s.identity.ID() || d.Source.Session != s.membership.Session || !s.scope.validDemand(*d) || kind(d.Want) == 0 || !s.membership.includes(d.Receiver) {
			return Event{}, stream.ErrForbidden
		}
		if m.Token != "" {
			ep, err := s.issued(m.Token, *d, true)
			if err != nil {
				return Event{}, err
			}
			e.Endpoint = ep
		}
		s.requests[m.ID] = &localRequest{d: *d}
		e.Demand = *d
		return e, nil
	}
	if r == nil {
		return Event{}, node.ErrBadRequest
	}
	// 已在途的确认和提案可能晚于本机取消到达，仅等结束通知。
	if r.cancelled && (m.Op == Ready || m.Op == Proposed) {
		return Event{}, nil
	}
	e.Demand = r.d
	switch m.Op {
	case Proposed:
		p := m.Proposal
		if p == nil || p.Service.ID != s.server || r.hash != "" || !r.check(*p) {
			return Event{}, stream.ErrForbidden
		}
		decision, err := p.Decision()
		if err != nil {
			return Event{}, errors.Join(stream.ErrForbidden, err)
		}
		r.d = p.Request.Demand
		e.Demand = r.d
		r.path = decision.Paths[decision.Index].Path
		e.SelectionReason, e.Timing = decision.Reason, decision.Paths[decision.Index].Timing
		r.hash = digest(m.ID, *p, r.path)
		e.Proposal = p
	case Ready:
		if r.ready || !r.accepted || m.Vote != r.hash {
			return Event{}, node.ErrDenied
		}
		r.ready = true
		e.Shared = m.Shared
	case Ended:
		// 无路可走时也允许两端查阅已核对的声明和逐条排除原因。
		if p := m.Proposal; p != nil && !r.cancelled {
			if m.Reason != "no_route" || r.hash != "" || p.Service.ID != s.server || !r.check(*p) {
				return Event{}, stream.ErrForbidden
			}
			decision, err := p.Decision()
			if !errors.Is(err, routing.ErrNoRoute) {
				return Event{}, stream.ErrForbidden
			}
			e.Proposal = p
			e.Demand = p.Request.Demand
			e.SelectionReason = decision.Reason
		}
		e.Reason = m.Reason
		delete(s.requests, m.ID)
		return e, nil
	default:
		return Event{}, node.ErrBadRequest
	}
	e.Path = r.path
	e.Path.Steps = slices.Clone(e.Path.Steps)
	return e, nil
}
