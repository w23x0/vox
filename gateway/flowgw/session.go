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
	Reason   string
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
	conn       *node.TalkConn
	unlink     func() bool
	mu         sync.Mutex
	requests   map[string]*localRequest
	roundTrip  time.Duration
	estimate   atomic.Bool
}

// Join 只建立协商连接，不发送内容、不授予任何模型调用权限。
func Join(ctx context.Context, c stream.Conn, o node.DialOptions) (*Session, error) {
	g, err := verify(o, stream.RightPlan)
	if err != nil {
		c.Close()
		return nil, err
	}
	m, err := membership(g)
	if err != nil {
		c.Close()
		return nil, err
	}
	call, err := node.Open(ctx, c, o, node.Request{Op: node.OpSession})
	if err != nil {
		return nil, err
	}
	s := &Session{identity: o.Identity, server: stream.EncodeID(g.Addr.Owner), membership: m, conn: call.Talk(), requests: make(map[string]*localRequest), roundTrip: call.HandshakeRTT()}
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

func (s *Session) Request(ctx context.Context, r Request) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	d := r.Demand
	if !r.valid(s.server) || d.Source.Session != s.membership.Session || d.Receiver != s.identity.ID() || !slices.Contains(s.membership.Peers, d.Source.Origin) {
		return "", stream.ErrForbidden
	}
	id := rand.Text()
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
	if r == nil || r.cancelled || r.need != nil || r.offer != nil || !offer.Send.valid(r.d, s.server, true) {
		s.mu.Unlock()
		return node.ErrBadRequest
	}
	d := r.d
	s.mu.Unlock()
	pub := s.resources(offer.Send)
	clean := Supply{Send: pub, Tokens: make(map[string]string)}
	permits := make(map[string]Permit)
	for _, ch := range pub.Channels {
		raw := offer.Tokens[ch.ID]
		if raw == "" || ch.Peer != s.server {
			continue
		}
		o := node.DialOptions{Identity: s.identity, Token: raw}
		g, err := verify(o, stream.RightFlow)
		if err != nil || stream.EncodeID(g.Addr.Owner) != s.server {
			return stream.ErrForbidden
		}
		p, err := permit(g)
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
	r.offer = &pub
	r.permits = permits
	s.mu.Unlock()
	return s.conn.SendJSON(ctx, b)
}

func (p Permit) matches(d routing.Demand, ch Channel) bool {
	return p.Channel == ch.ID && p.Input() == ch.Info && p.Topic.Source == d.Source && slices.Contains(p.Audience, d.Receiver)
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
	if p.Request.Demand != r.d {
		return false
	}
	if r.need != nil {
		return reflect.DeepEqual(p.Request, *r.need)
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
	r := s.requests[m.ID]
	e := Event{Kind: m.Op, ID: m.ID}
	if m.Op == Requested {
		d := m.Demand
		if r != nil || d == nil || d.Source.Origin != s.identity.ID() || d.Source.Session != s.membership.Session || !validSource(d.Source) || kind(d.Want) == 0 || !slices.Contains(s.membership.Peers, d.Receiver) {
			return Event{}, stream.ErrForbidden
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
		r.path = decision.Paths[decision.Index].Path
		r.hash = digest(m.ID, *p, r.path)
		e.Proposal = p
	case Ready:
		if r.ready || !r.accepted || m.Vote != r.hash {
			return Event{}, node.ErrDenied
		}
		r.ready = true
		e.Shared = m.Shared
	case Ended:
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
