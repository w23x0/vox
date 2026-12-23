package captiongw

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Pair 限定谁和谁可以协商。目标语种由听者在每次协商时提出，凭证不规定组队方式。
type Pair struct{ Session, From, To string }

func (p Pair) route(lang string) Route {
	return Route{Session: p.Session, Language: lang, From: p.From, To: p.To}
}

// Issue 只签协商权限，两端各一张。不能拿它牵线、传输音频或字幕。
func (p Pair) Issue(server *stream.Identity, holder string, expires time.Time) (*stream.Token, error) {
	// 协商范围中的 und 表示尚未指定目标语种。
	return p.route("und").issue(server, holder, expires, stream.RightSession, contract.KindControl, "")
}

func planFor(g *stream.Grant, id string) (Pair, error) {
	scope := g.Scope()
	if len(scope) != 1 || g.Rights != stream.RightSession || stream.EncodeID(g.Holder) != id || !g.AllowsKind(contract.KindControl) {
		return Pair{}, stream.ErrForbidden
	}
	r, err := parseRoute(scope[0], id)
	if err != nil || r.Language != "und" {
		return Pair{}, stream.ErrForbidden
	}
	return Pair{r.Session, r.From, r.To}, nil
}

// Participant 两个角色取其一。发声者在知道目标语种后再检查可用模型和授权。
// Accept 可以按当前用户设置否决某个提案。未提供时只按声明的能力和授权判断。
type Participant struct {
	Need   *Need
	Offer  func(language string) (Supply, error)
	Accept func(Proposal) bool
	// 控制和数据走同一网络时，可用握手耗时的一半粗估到服务端的单向时间。
	// 只填本端缺失的分段，不估算游戏和直连通道，不覆盖传入的样本。
	EstimateTransport bool
}

// Agreement 有效期跟随协商连接。对端退出、撤权或断线会取消 Context。
// 同一份协议仅供本端执行一次。改显示位置不需要重新协商。
type Agreement struct {
	proposal Proposal
	path     routing.Path
	sender   bool
	ctx      context.Context
	stop     context.CancelCauseFunc
	session  *flowgw.Session
	id       string
	identity *stream.Identity
	token    string // 只留获选的数据凭证
	used     atomic.Bool
}

func (a *Agreement) Proposal() Proposal       { return a.proposal.clone() }
func (a *Agreement) Choice() string           { return a.path.ID() }
func (a *Agreement) Context() context.Context { return a.ctx }
func (a *Agreement) Close() error             { a.stop(context.Canceled); return a.session.Close() }

// Path 返回实际选中的输入和步骤副本。Choice 对应它的计时标识。
func (a *Agreement) Path() routing.Path {
	return routing.Path{Input: a.path.Input, Steps: slices.Clone(a.path.Steps)}
}

func uplink(path routing.Path, server string) (routing.Hop, bool) {
	for _, step := range path.Steps {
		if h, ok := step.(routing.Hop); ok && h.To == server {
			return h, true
		}
	}
	return routing.Hop{}, false
}

// selectedToken 只允许使用所选上行声明的凭证，不能借另一条获准通道换模型或换付款方。
func selectedToken(p Proposal, path routing.Path, supply Supply, id *stream.Identity) (string, error) {
	h, ok := uplink(path, p.Service.ID)
	if !ok {
		return "", nil
	}
	o := node.DialOptions{Identity: id, Token: supply.Tokens[h.ID]}
	switch h.Supports {
	case routing.Captions:
		r, err := AuthorizedRoute(o)
		if err != nil || r != p.Route() {
			return "", stream.ErrForbidden
		}
	case routing.Voice:
		a := p.Service.Access[h.ID]
		tr, err := AuthorizedTranslation(o)
		if err != nil || tr.Route != p.Route() || tr.Profile != a.Profile || tr.Payment != a.Payment {
			return "", stream.ErrForbidden
		}
	default:
		return "", stream.ErrForbidden
	}
	return o.Token, nil
}

// 只向签发本次协商凭证的服务出示对应上行的权限。
func (pair Pair) authorize(g *stream.Grant) flowgw.Authorize {
	return func(o node.DialOptions, d routing.Demand, ch flowgw.Channel) (flowgw.Permit, error) {
		t, err := stream.ParseToken(o.Token)
		if err != nil || !t.Addr().Equal(g.Addr) {
			return flowgw.Permit{}, stream.ErrForbidden
		}
		p := flowgw.Permit{Topic: flowgw.Topic{Source: d.Source, Info: d.Want}, Channel: ch.ID, Audience: []string{d.Receiver}}
		route := pair.route(d.Want.Language)
		switch ch.Info.Kind {
		case routing.Captions:
			if r, err := AuthorizedRoute(o); err != nil || r != route {
				return flowgw.Permit{}, stream.ErrForbidden
			}
		case routing.Voice:
			tr, err := AuthorizedTranslation(o)
			if err != nil || tr.Route != route {
				return flowgw.Permit{}, stream.ErrForbidden
			}
			p.Process = &flowgw.Transform{Input: ch.Info, Model: tr.Profile, Payment: tr.Payment}
		default:
			return flowgw.Permit{}, stream.ErrForbidden
		}
		return p, nil
	}
}

func planEnd(reason string) error {
	switch reason {
	case "no_route":
		return routing.ErrNoRoute
	case "cancelled", "denied", "unavailable":
		return node.ErrDenied
	case "timeout":
		return context.DeadlineExceeded
	case "busy":
		return node.ErrLimit
	case "too_large":
		return node.ErrBadRequest
	default:
		return node.ErrOffline
	}
}

// Negotiate 使用通用会话协议协商一次字幕订阅。任一方否决或无法选路时，
// 两端都不会开始翻译。能组成提案时，Accept 也可通过 Decision 查看排除原因。
func Negotiate(ctx context.Context, conn stream.Conn, o node.DialOptions, who Participant) (*Agreement, error) {
	if o.Identity == nil {
		conn.Close()
		return nil, stream.ErrHolderMissing
	}
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		conn.Close()
		return nil, err
	}
	g, err := tok.Verify(tok.Addr(), stream.RightSession, stream.VerifyOptions{})
	if err != nil {
		conn.Close()
		return nil, err
	}
	pair, err := planFor(g, o.Identity.ID())
	if err != nil {
		conn.Close()
		return nil, err
	}
	sender := o.Identity.ID() == pair.From
	if sender != (who.Offer != nil) || sender == (who.Need != nil) {
		conn.Close()
		return nil, node.ErrBadRequest
	}
	s, err := flowgw.JoinScoped(ctx, conn, o, flowgw.Scope(pair), pair.authorize(g))
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	if who.EstimateTransport {
		s.EstimateTransport()
	}
	wait, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	server := stream.EncodeID(g.Addr.Owner)
	var id, lang string
	var supply Supply
	if sender {
		e, err := s.Recv(wait)
		if err != nil {
			return nil, err
		}
		lang = e.Demand.Want.Language
		if e.Kind != flowgw.Requested || !validLanguage(lang) || e.Demand.Want != target(lang) {
			return nil, node.ErrBadRequest
		}
		id = e.ID
		local, err := who.Offer(lang)
		if err != nil {
			return nil, err
		}
		supply.Offer = local.Offer.clone()
		if !supply.Offer.valid(pair, server, lang) {
			return nil, node.ErrBadRequest
		}
		supply.Tokens = make(map[string]string)
		for _, ch := range supply.Offer.Channels {
			if ch.Peer == server && (ch.Kind != routing.Voice || supply.Offer.Input.Info.Kind == routing.Voice) {
				supply.Tokens[ch.ID] = local.Tokens[ch.ID]
			}
		}
		if err = s.Offer(wait, id, flowgw.Supply{Send: supply.Offer.send(lang), Tokens: supply.Tokens}); err != nil {
			return nil, err
		}
	} else {
		need := who.Need.clone()
		lang = strings.ToLower(need.Language)
		need.Language = lang
		if !need.valid(pair, server) {
			return nil, node.ErrBadRequest
		}
		id, err = s.Request(wait, need.request(pair))
		if err != nil {
			return nil, err
		}
	}
	e, err := s.Recv(wait)
	if err != nil {
		return nil, err
	}
	if e.ID != id || e.Kind != flowgw.Proposed && e.Kind != flowgw.Ended {
		return nil, node.ErrBadRequest
	}
	if e.Proposal == nil {
		return nil, planEnd(e.Reason)
	}
	proposal, err := fromFlow(e.Proposal.Request, e.Proposal.Send, e.Proposal.Service)
	if err != nil || proposal.Pair != pair || proposal.Need.Language != lang {
		return nil, stream.ErrForbidden
	}
	permitted := who.Accept == nil || who.Accept(proposal.clone())
	if e.Kind == flowgw.Ended {
		return nil, planEnd(e.Reason)
	}
	if !permitted {
		_ = s.Cancel(wait, id)
		return nil, node.ErrDenied
	}
	var token string
	if sender {
		token, err = selectedToken(proposal, e.Path, supply, o.Identity)
		if err != nil {
			return nil, err
		}
	}
	if err = s.Accept(wait, id); err != nil {
		return nil, err
	}
	ready, err := s.Recv(wait)
	if err != nil {
		return nil, err
	}
	if ready.ID != id {
		return nil, node.ErrBadRequest
	}
	if ready.Kind == flowgw.Ended {
		return nil, planEnd(ready.Reason)
	}
	if ready.Kind != flowgw.Ready {
		return nil, node.ErrDenied
	}
	live, stop := context.WithCancelCause(ctx)
	result := &Agreement{proposal: proposal, path: ready.Path, sender: sender, ctx: live, stop: stop, session: s, id: id, identity: o.Identity, token: token}
	ok = true
	go func() {
		defer s.Close()
		end, err := s.Recv(live)
		switch {
		case err != nil:
			stop(err)
		case end.ID != id || end.Kind != flowgw.Ended:
			stop(node.ErrBadRequest)
		case end.Reason == "finished":
			stop(io.EOF)
		default:
			stop(planEnd(end.Reason))
		}
	}()
	return result, nil
}

var ErrExecuted = errors.New("这次协作已执行，不能重复翻译")

// Finish 在两端都处理完最后一帧后再释放控制连接，避免先退出的一端打断对端收尾。
// Run 成功时自动调用。手动控制数据连接时由两端分别调用，强制停止用 Close。
func (a *Agreement) Finish() error {
	if err := a.session.Finish(a.ctx, a.id); err != nil {
		return err
	}
	<-a.ctx.Done()
	if cause := context.Cause(a.ctx); cause != io.EOF {
		return cause
	}
	return nil
}
