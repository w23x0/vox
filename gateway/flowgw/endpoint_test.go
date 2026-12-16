package flowgw_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestEndpointScopeAndSelection(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "fr"})
	p := flowgw.Permit{
		Topic: topic, Channel: "one", Audience: []string{f.b.ID(), f.c.ID()},
		Process: &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service},
	}
	first := opts(f.a, f.issue(p, f.a))
	d := routing.Demand{Source: topic.Source, Receiver: f.b.ID(), Want: topic.Info}
	a := f.member(f.a)
	other := func() flowgw.Permit {
		q := p
		q.Channel = "two"
		q.Audience = []string{f.c.ID(), f.b.ID()}
		x := *q.Process
		q.Process = &x
		return q
	}
	eps, err := a.Endpoints(first, opts(f.a, f.issue(other(), f.a)), first)
	f.must(err)
	if len(eps) != 1 {
		t.Fatal("同范围通道被重复登记")
	}
	ep, err := eps.Match(d)
	f.must(err)
	scope := ep.Scope()
	scope.Audience[0] = f.d.ID()
	scope.Process.Model = "different"
	if ep.Scope().Channel != "" || ep.Scope().Process.Model != p.Process.Model || slices.Contains(ep.Scope().Audience, f.d.ID()) {
		t.Fatal("外部修改改变了端点范围")
	}

	for name, change := range map[string]func(*flowgw.Permit){
		"audience": func(q *flowgw.Permit) { q.Audience = []string{f.b.ID()} },
		"relay":    func(q *flowgw.Permit) { q.Process = nil },
		"model":    func(q *flowgw.Permit) { q.Process.Model = "another" },
		"payment":  func(q *flowgw.Permit) { q.Process.Payment = routing.Delegated },
		"input":    func(q *flowgw.Permit) { q.Process.Input = routing.Info{Kind: routing.Text} },
	} {
		t.Run(name, func(t *testing.T) {
			q := other()
			change(&q)
			eps, err := a.Endpoints(first, opts(f.a, f.issue(q, f.a)))
			if err != nil || len(eps) != 2 {
				t.Fatalf("不同授权合并了 %v", err)
			}
			if _, err := eps.Match(d); !errors.Is(err, flowgw.ErrAmbiguousPermit) {
				t.Fatal("应明确拒绝歧义", err)
			}
		})
	}
	for _, change := range []func(*flowgw.Permit){
		func(q *flowgw.Permit) { q.Topic.Info.Language = "en" },
		func(q *flowgw.Permit) { q.Topic.Source.Utterance = "43" },
		func(q *flowgw.Permit) { q.Topic.Source.Speaker = "other" },
		func(q *flowgw.Permit) { q.Audience = []string{f.c.ID()} },
	} {
		q := other()
		change(&q)
		eps, err := a.Endpoints(opts(f.a, f.issue(q, f.a)), first)
		f.must(err)
		got, err := eps.Match(d)
		if err != nil || len(eps) != 2 || got != eps[1] {
			t.Fatal("其他需求混入候选", err)
		}
	}
	if _, err := a.Endpoints(first, opts(f.a, f.issue(p, f.a))); !errors.Is(err, flowgw.ErrAmbiguousPermit) {
		t.Fatal("同通道 ID 的独立凭证互相覆盖", err)
	}
	q := other()
	q.Topic.Source.Session = "another"
	if _, err := a.Endpoints(first, opts(f.a, f.issue(q, f.a))); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal("跨会话", err)
	}
	if _, err := a.Endpoints(first, opts(f.b, f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b))); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal("跨身份", err)
	}
	server, err := stream.NewIdentity()
	f.must(err)
	foreign, err := other().Issue(server, f.a.ID(), time.Now().Add(time.Hour))
	f.must(err)
	if _, err := a.Endpoints(first, opts(f.a, foreign)); !errors.Is(err, stream.ErrWrongStream) {
		t.Fatal("跨签发节点", err)
	}
}

func TestEndpointNegotiatesOneDemandAndUsesSelectedLinks(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	a, b := f.member(f.a), f.member(f.b)
	a.EstimateTransport()
	b.EstimateTransport()
	token := func(id *stream.Identity, channel string, audience ...string) *stream.Token {
		return f.issue(flowgw.Permit{Topic: topic, Channel: channel, Audience: audience}, id)
	}
	bad := token(f.a, "a", f.b.ID())
	good := token(f.a, "b", f.b.ID())
	f.rev.Revoke(bad.IDs()[0], bad.NotAfter())
	ups, err := a.Endpoints(opts(f.a, good), opts(f.a, bad))
	f.must(err)
	no := token(f.b, "closed")
	f.rev.Revoke(no.IDs()[0], no.NotAfter())
	first := token(f.b, "a")
	downs, err := b.Endpoints(opts(f.b, token(f.b, "z")), opts(f.b, no), opts(f.b, first))
	f.must(err)
	if len(ups) != 1 || len(downs) != 1 {
		t.Fatal("通道数改变了端点数")
	}
	down, err := downs[0].Request(f.ctx, func(context.Context) (stream.Conn, error) { return f.dial(), nil })
	f.must(err)
	defer down.Close()
	requested := f.next(f.a, flowgw.Requested)
	// 两条下行已登记并随需求发出。提案前撤销第一条，确保实际读取后选中的 z。
	f.rev.Revoke(first.IDs()[0], first.NotAfter())
	if f.srv.Recheck() != 1 {
		t.Fatal("未登记第一条下行")
	}
	for len(f.srv.Active()) > len(f.members)+1 {
		select {
		case <-f.ctx.Done():
			t.Fatal("撤权未释放下行")
		case <-time.After(time.Millisecond):
		}
	}
	ep, err := ups.Match(requested.Demand)
	f.must(err)
	up, err := ep.Offer(f.ctx, requested, routing.Timing{})
	f.must(err)
	defer up.Close()
	left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
	if left.ID != down.ID() || right.ID != up.ID() || up.Channel(left) != "b" || down.Channel(right) != "z" {
		t.Fatal("双方未选中正确通道")
	}
	proposal := left.Proposal
	if len(proposal.Send.Inputs) != 1 || len(proposal.Send.Channels) != 2 || len(proposal.Request.Receive.Channels) != 2 ||
		!slices.Equal(proposal.Service.Subscriptions, []string{"z"}) {
		t.Fatal("候选未随同一份需求提交")
	}
	if _, ok := proposal.Service.Outputs["a"]; ok {
		t.Fatal("撤销的上行仍可使用")
	}
	fake := left
	fake.ID = "unrelated"
	if err := up.Accept(f.ctx, fake); !errors.Is(err, node.ErrDenied) {
		t.Fatal("不应确认其他需求", err)
	}
	f.must(up.Accept(f.ctx, left))
	f.must(down.Accept(f.ctx, right))
	sender, err := up.Ready(f.next(f.a, flowgw.Ready))
	f.must(err)
	ready := f.next(f.b, flowgw.Ready)
	receiver, err := down.Ready(ready)
	f.must(err)
	if sender.Permit.Channel != "b" || sender.Data.Token != good.String() || receiver.Permit.Channel != "z" || receiver.Link == nil {
		t.Fatal("执行通道与确认结果不符")
	}
	defer receiver.Link.Close()
	down.Close()
	if _, err := down.Ready(ready); !errors.Is(err, node.ErrDenied) {
		t.Fatal("重复交付", err)
	}
	w, err := flowgw.Open(f.ctx, f.dial(), sender.Data)
	f.must(err)
	defer w.Close()
	f.must(w.Send(f.ctx, contract.Text("new")))
	f.check(receiver.Link, contract.Text("new"))
	f.must(w.End(f.ctx))
	f.end(receiver.Link)
	f.end(w)
}
