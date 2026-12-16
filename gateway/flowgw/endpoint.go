package flowgw

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Endpoint 是一次会话中同一份收发范围的候选通道。它只处理经过签发节点的
// 协商，不读事件、不选择本机内容，也不授予发送或启动模型的许可。
type Endpoint struct {
	session *Session
	scope   Permit
	data    map[string]node.DialOptions
}

type Endpoints []*Endpoint

// ErrAmbiguousPermit 表示仅凭需求无法确定受众、处理方式或具体凭证。
var ErrAmbiguousPermit = errors.New("flowgw: 匹配到不同的授权，请明确选择凭证")

// Endpoints 只整理本次调用明确提供的凭证。不同插件、连接或用户选择应分别调用。
// 同一范围内的通道按 ID 排序，等耗时情况下选路不依赖文件名或加载顺序。
func (s *Session) Endpoints(credentials ...node.DialOptions) (Endpoints, error) {
	var out Endpoints
	for _, o := range credentials {
		g, err := verify(o, stream.RightFlow)
		if err != nil {
			return nil, err
		}
		if stream.EncodeID(g.Addr.Owner) != s.server || !g.Addr.Equal(stream.NodeAddr(g.Addr.Owner)) {
			return nil, stream.ErrWrongStream
		}
		p, err := permit(g)
		if err != nil || o.Identity.ID() != s.identity.ID() || p.Topic.Source.Session != s.membership.Session {
			return nil, stream.ErrForbidden
		}
		channel := p.Channel
		p.Channel = ""
		var ep *Endpoint
		for _, candidate := range out {
			if sameScope(candidate.scope, p) {
				ep = candidate
				break
			}
		}
		if ep == nil {
			ep = &Endpoint{session: s, scope: p, data: make(map[string]node.DialOptions)}
			out = append(out, ep)
		}
		// 协议按通道 ID 索引凭证。同一 ID 的两张独立凭证不能相互覆盖。
		if old, ok := ep.data[channel]; ok && old.Token != o.Token {
			return nil, ErrAmbiguousPermit
		}
		ep.data[channel] = o
	}
	return out, nil
}

func sameScope(a, b Permit) bool {
	// permit 已按签名范围校验受众的规范顺序。
	return a.Topic == b.Topic && slices.Equal(a.Audience, b.Audience) &&
		(a.Process == nil && b.Process == nil || a.Process != nil && b.Process != nil && *a.Process == *b.Process)
}

// Scope 返回候选通道共享的范围，Channel 留空。实际通道由 Ready 决定。
func (ep *Endpoint) Scope() Permit {
	p := ep.scope
	p.Audience = slices.Clone(p.Audience)
	if p.Process != nil {
		x := *p.Process
		p.Process = &x
	}
	return p
}

func (ep *Endpoint) Sending() bool {
	return ep.scope.Topic.Source.Origin == ep.session.identity.ID()
}

func (ep *Endpoint) matches(d routing.Demand) bool {
	return ep.Sending() && ep.scope.Topic == (Topic{Source: d.Source, Info: d.Want}) &&
		slices.Contains(ep.scope.Audience, d.Receiver)
}

// Match 只返回唯一匹配的发布范围。调用方也可显式选定一个端点再 Offer。
func (all Endpoints) Match(d routing.Demand) (*Endpoint, error) {
	var found *Endpoint
	for _, ep := range all {
		if !ep.matches(d) {
			continue
		}
		if found != nil {
			return nil, ErrAmbiguousPermit
		}
		found = ep
	}
	if found == nil {
		return nil, node.ErrDenied
	}
	return found, nil
}

// Exchange 保存一次协商中本机提供的通道。调用方按会话事件顺序使用，结束或
// 放弃时 Close 释放尚未交付的下行连接，主动撤回需求仍用 Session.Cancel。
type Exchange struct {
	ep       *Endpoint
	id       string
	demand   routing.Demand
	links    map[string]*Link
	selected string
}

func (x *Exchange) ID() string { return x.id }

func (x *Exchange) Close() {
	for id, l := range x.links {
		_ = l.Close()
		delete(x.links, id)
	}
}

// Request 先逐一登记同一需求的候选下行，至少一条成功即可提交一次需求。
// dial 只连接当前会话的节点。调用方应在收到 Ready 后读获选的 Link。
func (ep *Endpoint) Request(ctx context.Context, dial func(context.Context) (stream.Conn, error)) (*Exchange, error) {
	p := ep.scope
	s := ep.session
	if ep.Sending() || !slices.Contains(s.membership.Peers, p.Topic.Source.Origin) {
		return nil, stream.ErrForbidden
	}
	d := routing.Demand{Source: p.Topic.Source, Receiver: s.identity.ID(), Want: p.Topic.Info}
	x := &Exchange{ep: ep, demand: d, links: make(map[string]*Link)}
	req := Request{Demand: d}
	var err error
	for _, id := range slices.Sorted(maps.Keys(ep.data)) {
		var c stream.Conn
		c, err = dial(ctx)
		if err != nil {
			continue
		}
		var l *Link
		l, err = Open(ctx, c, ep.data[id])
		if err != nil {
			continue
		}
		x.links[id] = l
		req.Receive.Channels = append(req.Receive.Channels, Channel{ID: id, Peer: s.server, Info: p.Topic.Info})
	}
	if len(x.links) == 0 {
		return nil, err
	}
	x.id, err = s.Request(ctx, req)
	if err != nil {
		x.Close()
		return nil, err
	}
	return x, nil
}

// Offer 将同一输入和全部等价上行交给 Session 校验。输入此前的耗时未知时
// 传零值，不能把已加工的结果记作零耗时的原始输入。
func (ep *Endpoint) Offer(ctx context.Context, e Event, elapsed routing.Timing) (*Exchange, error) {
	if e.Kind != Requested || !ep.matches(e.Demand) {
		return nil, node.ErrDenied
	}
	p := ep.scope
	src := p.Topic.Source
	in := routing.Input{ID: src.Track, At: src.Origin, Source: src, Info: p.Input(), Elapsed: elapsed}
	offer := Supply{Send: Resources{Inputs: []routing.Input{in}}, Tokens: make(map[string]string)}
	for _, id := range slices.Sorted(maps.Keys(ep.data)) {
		offer.Send.Channels = append(offer.Send.Channels, Channel{ID: id, Peer: ep.session.server, Info: in.Info})
		offer.Tokens[id] = ep.data[id].Token
	}
	if err := ep.session.Offer(ctx, e.ID, offer); err != nil {
		return nil, err
	}
	return &Exchange{ep: ep, id: e.ID, demand: e.Demand}, nil
}

// Channel 返回 Session 复算出的本机通道，不匹配时返回空串。不能凭同名通道
// 误认对方的一段，也不能执行接收端本机已有的输入或其他传输方式。
func (x *Exchange) Channel(e Event) string {
	if e.ID != x.id || e.Demand != x.demand || len(e.Path.Steps) == 0 {
		return ""
	}
	s := x.ep.session
	i, from, to, info := 0, s.identity.ID(), s.server, x.ep.scope.Input()
	if !x.ep.Sending() {
		i, from, to = len(e.Path.Steps)-1, to, from
	}
	h, ok := e.Path.Steps[i].(routing.Hop)
	if !ok || h.From != from || h.To != to || h.Only != info {
		return ""
	}
	if _, ok := x.ep.data[h.ID]; !ok || x.links != nil && x.links[h.ID] == nil {
		return ""
	}
	return h.ID
}

// Accept 只确认本次声明过的通道，释放落选的下行。确认后仍需等待 Ready。
func (x *Exchange) Accept(ctx context.Context, e Event) error {
	id := x.Channel(e)
	if e.Kind != Proposed || id == "" {
		return node.ErrDenied
	}
	if err := x.ep.session.Accept(ctx, x.id); err != nil {
		return err
	}
	x.selected = id
	for other, l := range x.links {
		if other != id {
			_ = l.Close()
			delete(x.links, other)
		}
	}
	return nil
}

// Selection 在发布端给出获选的凭证，在接收端交付已登记的连接（由调用方关闭）。
type Selection struct {
	Permit Permit
	Data   node.DialOptions
	Link   *Link
}

func (x *Exchange) Ready(e Event) (Selection, error) {
	id := x.selected
	if e.Kind != Ready || id == "" || id != x.Channel(e) {
		return Selection{}, node.ErrDenied
	}
	x.selected = ""
	p := x.ep.Scope()
	p.Channel = id
	result := Selection{Permit: p}
	if x.ep.Sending() {
		result.Data = x.ep.data[id]
	} else {
		result.Link = x.links[id]
		delete(x.links, id)
	}
	return result, nil
}
