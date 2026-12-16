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

// OnChannel 将后续需求限定在已经选中的同一通道。加入共享时仍要对
// 新接收者独立协商和验证凭证，不能回退到别的上行。
func (ep *Endpoint) OnChannel(id string) (*Endpoint, error) {
	o, ok := ep.data[id]
	if !ok {
		return nil, node.ErrDenied
	}
	return &Endpoint{session: ep.session, scope: ep.scope, data: map[string]node.DialOptions{id: o}}, nil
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
	request  *localRequest
	links    map[string]*Link
	selected selection
	aliases  bool // 本次只提交了不可拆分的本机路径
	closed   bool
}

// 绑定本次需求。即使 Recv 已读到 Ended 并从会话表删除了它，调用方仍可
// 按事件顺序核对先前收到的 Ready，读完已交付的下行。
func (s *Session) exchangeRequest(id string, d routing.Demand) *localRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.requests[id]
	if r == nil || r.d != d {
		return nil
	}
	return r
}

func (x *Exchange) ID() string { return x.id }

func (x *Exchange) Close() {
	x.closed = true
	for id, l := range x.links {
		_ = l.Close()
		delete(x.links, id)
	}
}

// Request 先逐一登记同一需求的候选下行，至少一条成功即可提交一次需求。
// dial 只连接当前会话的节点。调用方应在收到 Ready 后读获选的 Link。
func (ep *Endpoint) Request(ctx context.Context, dial func(context.Context) (stream.Conn, error)) (*Exchange, error) {
	return ep.request(ctx, dial, Resources{})
}

// RequestCandidates 在同一次需求中比较网络下行与接收端已有的同源输入。
// source 必须来自宿主实际批准的流。只提交格式、别名和耗时，不上传本机内容。
func (ep *Endpoint) RequestCandidates(ctx context.Context, dial func(context.Context) (stream.Conn, error), source routing.Source, c routing.LocalCandidates) (*Exchange, error) {
	if source != ep.scope.Topic.Source {
		return nil, node.ErrDenied
	}
	local, err := ep.candidates(c, "")
	if err != nil {
		return nil, err
	}
	return ep.request(ctx, dial, local)
}

func (ep *Endpoint) request(ctx context.Context, dial func(context.Context) (stream.Conn, error), local Resources) (*Exchange, error) {
	p := ep.scope
	s := ep.session
	if ep.Sending() || !slices.Contains(s.membership.Peers, p.Topic.Source.Origin) {
		return nil, stream.ErrForbidden
	}
	d := routing.Demand{Source: p.Topic.Source, Receiver: s.identity.ID(), Want: p.Topic.Info}
	if !local.valid(d, s.server, false) || dial == nil {
		return nil, node.ErrBadRequest
	}
	x := &Exchange{ep: ep, links: make(map[string]*Link), aliases: len(local.Inputs) != 0}
	req := Request{Demand: d, Receive: local, CompareLocal: len(local.Models) != 0 && d.Source.Utterance == ""}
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
	// 数据连接全不可用时，已鉴权的控制会话仍可协商单独获准的本机路径。
	if len(x.links) == 0 && len(local.Inputs) == 0 {
		return nil, err
	}
	x.id, err = s.Request(ctx, req)
	if err != nil {
		x.Close()
		return nil, err
	}
	x.request = s.exchangeRequest(x.id, d)
	return x, nil
}

// Offer 将同一输入和全部等价上行交给 Session 校验。输入此前的耗时未知时
// 传零值，不能把已加工的结果记作零耗时的原始输入。
func (ep *Endpoint) Offer(ctx context.Context, e Event, elapsed routing.Timing) (*Exchange, error) {
	return ep.OfferCandidates(ctx, e, routing.LocalCandidates{
		Input: ep.scope.Topic.Source.Track, Info: ep.scope.Input(), Elapsed: elapsed,
	}, "")
}

// OfferCandidates 把宿主批准的每条完整路径作为一次不可拆分的本机转换。
// 上行格式由凭证决定。共享时传入已选的别名，只能继续使用同一个结果。
func (ep *Endpoint) OfferCandidates(ctx context.Context, e Event, c routing.LocalCandidates, shared string) (*Exchange, error) {
	local, err := ep.candidates(c, shared)
	if err != nil {
		return nil, err
	}
	x, err := ep.OfferLocal(ctx, e, local.Inputs, local.Models)
	if err != nil {
		return nil, err
	}
	x.aliases = true
	return x, nil
}

// 来源标识不随处理位置改变。候选始终属于提交它的节点。
func (ep *Endpoint) candidates(c routing.LocalCandidates, shared string) (Resources, error) {
	if shared != "" && !c.Allows(shared) {
		return Resources{}, node.ErrDenied
	}
	want := ep.scope.Input()
	in := routing.Input{ID: c.Input, At: ep.session.identity.ID(), Source: ep.scope.Topic.Source, Info: c.Info, Elapsed: c.Elapsed}
	if len(c.Options) == 0 {
		if c.Info.Kind != want.Kind || want.Language != "" && c.Info.Language != want.Language {
			return Resources{}, node.ErrDenied
		}
		// 凭证未限定语种时只声明允许传送的格式。
		in.Info = want
	}
	var models []routing.Model
	seen := map[string]bool{c.Input: true}
	for _, o := range c.Options {
		if seen[o.ID] || !name.MatchString(o.ID) || !o.Elapsed.Valid() {
			return Resources{}, node.ErrBadRequest
		}
		seen[o.ID] = true
		if shared != "" && o.ID != shared {
			continue
		}
		models = append(models, routing.Model{At: in.At, Name: o.ID, Input: c.Info, Output: want,
			Payment: routing.Own, Authorized: true, Available: true, Elapsed: o.Elapsed})
	}
	return Resources{Inputs: []routing.Input{in}, Models: models}, nil
}

// OfferLocal 提交至少一份输入和可选的本机模型。调用方填全输入的 At、Source，
// 模型的 At 必须是本机，Payment 必须是 routing.Own。输入可先经本机转换，
// 只有符合凭证的结果能上行。这里只协商路径，收到 Ready 后才可执行获选步骤。
func (ep *Endpoint) OfferLocal(ctx context.Context, e Event, inputs []routing.Input, models []routing.Model) (*Exchange, error) {
	if e.Kind != Requested || !ep.matches(e.Demand) {
		return nil, node.ErrDenied
	}
	r := ep.session.exchangeRequest(e.ID, e.Demand)
	if r == nil {
		return nil, node.ErrDenied
	}
	if len(inputs) == 0 {
		return nil, node.ErrBadRequest
	}
	offer := Supply{Send: Resources{Inputs: inputs, Models: models}, Tokens: make(map[string]string)}
	for _, id := range slices.Sorted(maps.Keys(ep.data)) {
		offer.Send.Channels = append(offer.Send.Channels, Channel{ID: id, Peer: ep.session.server, Info: ep.scope.Input()})
		offer.Tokens[id] = ep.data[id].Token
	}
	if err := ep.session.Offer(ctx, e.ID, offer); err != nil {
		return nil, err
	}
	return &Exchange{ep: ep, id: e.ID, request: r}, nil
}

// Session 已对照本次资源副本核实提案，并用 Decision 选出获准且可用的路径。
// Event 可被调用方修改，须逐项比对原输入和全部步骤。Path.ID 不含耗时和授权状态。
func (x *Exchange) verified(e Event) (routing.Path, bool) {
	if x.closed || e.ID != x.id || e.Reason != "" {
		return routing.Path{}, false
	}
	s := x.ep.session
	s.mu.Lock()
	r := x.request
	if r == nil || r.cancelled || r.d != e.Demand || r.hash == "" {
		s.mu.Unlock()
		return routing.Path{}, false
	}
	path, hash, ready := r.path, r.hash, r.ready
	active := s.requests[x.id] == r
	s.mu.Unlock()
	if path.Input != e.Path.Input || !slices.Equal(path.Steps, e.Path.Steps) {
		return routing.Path{}, false
	}
	switch e.Kind {
	case Proposed:
		if !active || e.Shared || e.Proposal == nil || digest(x.id, *e.Proposal, path) != hash {
			return routing.Path{}, false
		}
	case Ready:
		if !ready || e.Proposal != nil || path.Input.At == e.Demand.Receiver && (!active || e.Shared) {
			return routing.Path{}, false
		}
	default:
		return routing.Path{}, false
	}
	return path, true
}

// selection 的零值表示未通过核对。接收端在本机完成时不使用任何通道。
type selection struct {
	channel, choice string
	atReceiver      bool
}

func (x *Exchange) resolve(e Event) selection {
	path, ok := x.verified(e)
	if !ok {
		return selection{}
	}
	steps := path.Steps
	if path.Input.At == e.Demand.Receiver {
		// 只有接收端能执行这份本机处理。发布端只需确认，无权得到上行。
		if x.ep.Sending() {
			return selection{atReceiver: true}
		}
		choice := localAlias(path.Input, steps)
		if !x.aliases || choice == "" {
			return selection{}
		}
		return selection{atReceiver: true, choice: choice}
	}
	if len(steps) == 0 {
		return selection{}
	}
	s := x.ep.session
	i, from, to := len(steps)-1, s.server, s.identity.ID()
	if x.ep.Sending() {
		from, to = to, from
		i = slices.IndexFunc(steps, func(step routing.Step) bool {
			_, ok := step.(routing.Hop)
			return ok
		})
		if i < 0 {
			return selection{}
		}
	}
	h, ok := steps[i].(routing.Hop)
	if !ok || h.From != from || h.To != to || h.Only != x.ep.scope.Input() {
		return selection{}
	}
	if _, ok := x.ep.data[h.ID]; !ok || x.links != nil && x.links[h.ID] == nil {
		return selection{}
	}
	pick := selection{channel: h.ID}
	if x.ep.Sending() && x.aliases {
		pick.choice = localAlias(path.Input, steps[:i])
		if pick.choice == "" {
			return selection{}
		}
	}
	return pick
}

// 宿主把完整本机处理合成一项。只有输入本身或这项转换能用于激活。
func localAlias(in routing.Input, steps []routing.Step) string {
	if len(steps) == 0 {
		return in.ID
	}
	if len(steps) == 1 {
		if m, ok := steps[0].(routing.Model); ok && m.At == in.At {
			return m.Name
		}
	}
	return ""
}

// Channel 只返回 Session 核对过的本端通道。接收端本机完成时没有通道。
func (x *Exchange) Channel(e Event) string { return x.resolve(e).channel }

// AtReceiver 仅在核实选中的完整路径由接收端本机完成时返回真。
func (x *Exchange) AtReceiver(e Event) bool { return x.resolve(e).atReceiver }

// Match 返回本机通道和应执行的本机候选别名。接收端本机完成时，发布方
// 两项都为空，用 AtReceiver 核实。提案只用于核对，收到 Ready 后才能执行。
func (x *Exchange) Match(e Event) (channel, choice string) {
	p := x.resolve(e)
	return p.channel, p.choice
}

// Accept 确认本次核准的路径并释放未选中的下行。确认后仍需等待 Ready。
func (x *Exchange) Accept(ctx context.Context, e Event) error {
	p := x.resolve(e)
	if e.Kind != Proposed || p == (selection{}) {
		return node.ErrDenied
	}
	if err := x.ep.session.Accept(ctx, x.id); err != nil {
		return err
	}
	x.selected = p
	for other, l := range x.links {
		if other != p.channel {
			_ = l.Close()
			delete(x.links, other)
		}
	}
	return nil
}

// Selection 只交付获选资源。AtReceiver 为真时双方均无数据凭证或连接，
// 仅接收端得到本机 Choice。经过网络时由接收方负责关闭获选的 Link。
type Selection struct {
	Permit     Permit
	Data       node.DialOptions
	Link       *Link
	AtReceiver bool
	Choice     string
}

func (x *Exchange) Ready(e Event) (Selection, error) {
	p := x.selected
	if e.Kind != Ready || p == (selection{}) || p != x.resolve(e) {
		return Selection{}, node.ErrDenied
	}
	x.selected = selection{}
	result := Selection{AtReceiver: p.atReceiver, Choice: p.choice}
	if p.atReceiver {
		return result, nil
	}
	result.Permit = x.ep.Scope()
	result.Permit.Channel = p.channel
	if x.ep.Sending() {
		result.Data = x.ep.data[p.channel]
	} else {
		result.Link = x.links[p.channel]
		delete(x.links, p.channel)
	}
	return result, nil
}
