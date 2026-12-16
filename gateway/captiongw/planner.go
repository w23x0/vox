package captiongw

import (
	"context"
	"time"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Planner 将旧凭证及已登记的字幕端口适配到通用协商服务。
type Planner struct {
	server     *Server
	relay      bool
	translator *Translator
	check      func(node.Caller, node.Request) error
	// Sessions 也可直接挂接同一节点的成员协商和信息流操作。
	Sessions flowgw.Server
}

type permission struct {
	ctx context.Context
	dst *receiver
	id  stream.TokenID
}

// NewPlanner 在服务启动前调用。启用后该 Server 的所有上行都要经过协商。
// relay 和 translator 只表示部署开放了什么，不能代替各方的独立授权。
// check 传入 nodegw.Server.Check，与真正发数据时使用相同的撤销和接入规则。
func NewPlanner(s *Server, relay bool, t *Translator, check func(node.Caller, node.Request) error) *Planner {
	s.plans = make(map[Route]*permission)
	return &Planner{server: s, relay: relay, translator: t, check: check}
}

// Serve 只解释凭证范围。多端匹配、提案、否决、确认、断线及结束统一由会话处理。
func (p *Planner) Serve(ctx context.Context, sc *node.ServerConn) error {
	c := sc.Caller()
	pair, err := planFor(c.Grant, c.ID)
	if err != nil {
		sc.Reject(err)
		return err
	}
	return p.Sessions.ServeScoped(ctx, sc, flowgw.Scope(pair), p.resolve)
}

func (p *Planner) resolve(c node.Caller, req flowgw.Request, offer flowgw.Supply) (flowgw.Service, flowgw.Reserve, error) {
	server := stream.EncodeID(c.Grant.Addr.Owner)
	proposal, err := fromFlow(req, offer.Send, flowgw.Service{ID: server})
	if err != nil {
		return flowgw.Service{}, nil, err
	}
	route := proposal.Route()
	supply := Supply{Offer: proposal.Offer, Tokens: offer.Tokens}
	service, dst, rights := p.capabilities(c, route, supply)
	proposal.Service = service
	// 表决时只占用所选端口，执行前再检查撤权和额度。
	reserve := func(ctx context.Context, path routing.Path, lost func()) error {
		h, ok := uplink(path, server)
		if !ok {
			return nil
		}
		_, current, again := p.capabilities(c, route, supply)
		id, ok := again[h.ID]
		if !ok || current != dst || dst == nil || id != rights[h.ID] || !p.authorize(ctx, route, dst, id, lost) {
			return node.ErrDenied
		}
		return nil
	}
	return proposal.service(), reserve, nil
}

func (p *Planner) authorize(ctx context.Context, route Route, dst *receiver, id stream.TokenID, lost func()) bool {
	s := p.server
	s.mu.Lock()
	defer s.mu.Unlock()
	if dst.ctx.Err() != nil || dst.claimed || ctx.Err() != nil || s.waiting[route] != dst {
		return false
	}
	permit := &permission{ctx: ctx, id: id, dst: dst}
	s.plans[route] = permit
	// 已经协商好、发声者尚未开始送数据时，接收端也可能被撤权或断线。
	// 开始后由实际的数据连接回传结束原因，避免覆盖限额、上游拒绝等具体错误。
	context.AfterFunc(dst.ctx, func() {
		s.mu.Lock()
		pending := !dst.claimed && s.plans[route] == permit
		s.mu.Unlock()
		if pending {
			lost()
		}
	})
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		if s.plans[route] == permit {
			delete(s.plans, route)
		}
		s.mu.Unlock()
		dst.stop(node.ErrOffline)
	})
	return true
}

// verify 在已证明身份的协商连接上检查同一持有者的数据权限，不接收厂商令牌。
func (p *Planner) verify(c node.Caller, raw string, right stream.Rights, op string) *stream.Grant {
	tok, err := stream.ParseToken(raw)
	if err != nil || !tok.Sealed() {
		return nil
	}
	now := time.Now()
	g, err := tok.Verify(c.Grant.Addr, right, stream.VerifyOptions{Now: now})
	if err != nil || len(g.IDs) != 1 || !now.Before(g.NotAfter) || now.Before(g.NotBefore) || stream.EncodeID(g.Holder) != c.ID {
		return nil
	}
	c.Grant = g
	if p.check != nil && p.check(c, node.Request{Op: op}) != nil {
		return nil
	}
	return g
}

func (p *Planner) capabilities(c node.Caller, route Route, supply Supply) (Service, *receiver, map[string]stream.TokenID) {
	so := Service{ID: stream.EncodeID(c.Grant.Addr.Owner), Access: make(map[string]Access)}
	ids := make(map[string]stream.TokenID)
	p.server.mu.Lock()
	dst := p.server.waiting[route]
	so.Receiving = dst != nil && !dst.claimed && dst.ctx.Err() == nil
	p.server.mu.Unlock()
	for _, ch := range supply.Offer.Channels {
		if ch.Peer != so.ID {
			continue
		}
		raw := supply.Tokens[ch.ID]
		switch ch.Kind {
		case routing.Captions:
			if !p.relay {
				continue
			}
			g := p.verify(c, raw, stream.RightCaption, node.OpCaption)
			if g == nil {
				continue
			}
			if got, err := routeFor(g, c.ID); err != nil || got != route {
				continue
			}
			so.Access[ch.ID] = Access{}
			ids[ch.ID] = g.IDs[0]
		case routing.Voice:
			if p.translator == nil || supply.Offer.Input.Info.Kind != routing.Voice {
				continue
			}
			g := p.verify(c, raw, stream.RightTranslate, node.OpTranslate)
			if g == nil {
				continue
			}
			tr, err := translationFor(g, c.ID)
			if err != nil || tr.Route != route {
				continue
			}
			m, err := p.translator.model(tr)
			if err != nil {
				continue
			}
			limited := !p.translator.available(g.IDs[0], m.spec.AudioIn.Rate)
			so.Access[ch.ID] = Access{Profile: tr.Profile, Payment: tr.Payment, Elapsed: p.translator.timing(tr), AtLimit: limited}
			if !limited {
				ids[ch.ID] = g.IDs[0]
			}
		}
	}
	return so, dst, ids
}
