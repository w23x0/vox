package captiongw

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Planner 只收发协商所需的字段，不转发原始 JSON 或任何内容帧。
type Planner struct {
	server     *Server
	relay      bool
	translator *Translator
	check      func(node.Caller, node.Request) error
	mu         sync.Mutex
	rounds     map[Pair]*round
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
	return &Planner{server: s, relay: relay, translator: t, check: check, rounds: make(map[Pair]*round)}
}

type member struct {
	caller node.Caller
	conn   *node.TalkConn
	in     chan json.RawMessage
}
type round struct {
	ctx  context.Context
	stop context.CancelCauseFunc
	a, b *member
}

// Serve 接入 nodegw.Server.Plan。一份协商与两条连接同生共死，撤权、掉线均须重新协商。
func (p *Planner) Serve(ctx context.Context, sc *node.ServerConn) error {
	caller := sc.Caller()
	pair, err := planFor(caller.Grant, caller.ID)
	if err != nil {
		sc.Reject(err)
		return err
	}
	defer sc.Close()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(wait, node.Welcome{})
	cancel()
	if err != nil {
		return err
	}
	me := &member{caller: caller, conn: sc.Talk(), in: make(chan json.RawMessage)}
	p.mu.Lock()
	r := p.rounds[pair]
	if r == nil || r.ctx.Err() != nil {
		base, stop := context.WithCancelCause(context.Background())
		r = &round{ctx: base, stop: stop}
		p.rounds[pair] = r
	}
	slot := &r.a
	if caller.ID == pair.To {
		slot = &r.b
	}
	if *slot != nil {
		p.mu.Unlock()
		me.conn.Reject(node.ErrDenied)
		return node.ErrDenied
	}
	*slot = me
	paired := r.a != nil && r.b != nil
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if p.rounds[pair] == r {
			delete(p.rounds, pair)
		}
		p.mu.Unlock()
	}()
	go me.read(r)
	if paired {
		go func() {
			w, cancel := context.WithTimeout(r.ctx, 30*time.Second)
			defer cancel()
			if err := p.agree(w, pair, r); err != nil {
				r.stop(err)
			}
		}()
	}
	// 只限制等同伴和协商的时间，达成一致后的期限由双方凭证和连接决定。
	if !paired {
		timer := time.AfterFunc(30*time.Second, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if r.a == nil || r.b == nil {
				r.stop(node.ErrOffline)
			}
		})
		defer timer.Stop()
	}
	select {
	case <-ctx.Done():
		r.stop(node.ErrOffline)
	case <-r.ctx.Done():
	}
	err = context.Cause(r.ctx)
	if err == io.EOF {
		err = nil
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	end, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = me.conn.SendDone(end, err, nil)
	return err
}

func (m *member) read(r *round) {
	for {
		msg, err := m.conn.Recv(context.Background())
		if err != nil {
			r.stop(node.ErrOffline)
			return
		}
		if msg.JSON == nil || len(msg.JSON) > maxPlanMessage {
			r.stop(node.ErrBadRequest)
			return
		}
		select {
		case m.in <- msg.JSON:
		case <-r.ctx.Done():
			return
		}
	}
}

func (m *member) recv(ctx context.Context, v any) error {
	select {
	case <-ctx.Done():
		return node.ErrOffline
	case raw := <-m.in:
		if !strictJSON(raw, v) {
			return node.ErrBadRequest
		}
		return nil
	}
}

func (p *Planner) agree(ctx context.Context, pair Pair, r *round) error {
	server := stream.EncodeID(r.a.caller.Grant.Addr.Owner)
	var need Need
	if err := r.b.recv(ctx, &need); err != nil || !need.valid(pair, server) {
		return node.ErrBadRequest
	}
	if err := r.a.conn.SendJSON(ctx, need.Language); err != nil {
		return node.ErrOffline
	}
	var supply Supply
	if err := r.a.recv(ctx, &supply); err != nil {
		return err
	}
	proposal := Proposal{Pair: pair, Need: need, Offer: supply.Offer}
	if !supply.Offer.valid(pair, server, need.Language) {
		return node.ErrBadRequest
	}
	s, dst, rights := p.capabilities(r.a.caller, proposal.Route(), supply)
	proposal.Service = s
	for _, m := range []*member{r.a, r.b} {
		if err := sendControl(ctx, m.conn, proposal); err != nil {
			return err
		}
	}
	d, err := proposal.Decision()
	if err != nil {
		return node.ErrNoRoute
	}
	path := d.Paths[d.Index].Path
	choice := vote(proposal, path)
	for _, m := range []*member{r.a, r.b} {
		var vote string
		if err := m.recv(ctx, &vote); err != nil || vote != choice {
			return node.ErrDenied
		}
	}
	if h, hasUplink := uplink(path, server); hasUplink {
		// 表决期间接收端、撤权名单或额度可能变动，执行前再验证一次。
		_, current, again := p.capabilities(r.a.caller, proposal.Route(), supply)
		id, ok := again[h.ID]
		if !ok || current != dst || dst == nil || id != rights[h.ID] {
			return node.ErrDenied
		}
		if !p.authorize(proposal.Route(), r, dst, id) {
			return node.ErrDenied
		}
	}
	for _, m := range []*member{r.b, r.a} {
		if err := m.conn.SendJSON(ctx, choice); err != nil {
			return node.ErrOffline
		}
	}
	// 字幕发送结束与接收端读完不一定同时发生。等两端各一次完成确认，再结束控制连接。
	go func() {
		var aDone, bDone bool
		for !aDone || !bDone {
			select {
			case <-r.ctx.Done():
				return
			case raw := <-r.a.in:
				if aDone || string(raw) != `"finished"` {
					r.stop(node.ErrBadRequest)
					return
				}
				aDone = true
			case raw := <-r.b.in:
				if bDone || string(raw) != `"finished"` {
					r.stop(node.ErrBadRequest)
					return
				}
				bDone = true
			}
		}
		r.stop(io.EOF)
	}()
	return nil
}

func (p *Planner) authorize(route Route, r *round, dst *receiver, id stream.TokenID) bool {
	s := p.server
	s.mu.Lock()
	defer s.mu.Unlock()
	if dst.ctx.Err() != nil || dst.claimed || r.ctx.Err() != nil || s.waiting[route] != dst {
		return false
	}
	permit := &permission{ctx: r.ctx, id: id, dst: dst}
	s.plans[route] = permit
	// 已经协商好、发声者尚未开始送数据时，接收端也可能被撤权或断线。
	// 开始后由实际的数据连接回传结束原因，避免覆盖限额、上游拒绝等具体错误。
	context.AfterFunc(dst.ctx, func() {
		s.mu.Lock()
		pending := !dst.claimed && s.plans[route] == permit
		s.mu.Unlock()
		if pending {
			r.stop(node.ErrOffline)
		}
	})
	context.AfterFunc(r.ctx, func() {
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
