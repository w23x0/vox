package captiongw_test

import (
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

type groupCall struct {
	*fixture
	sessions map[string]*flowgw.Session
	up       flowgw.Permit
	writer   node.DialOptions
	subs     map[string]*flowgw.Link
	ids      map[string]string
}

func (f *fixture) group(ten *engine.Tenant, policy captiongw.TranslationPolicy, payment routing.Payment) *groupCall {
	f.t.Helper()
	translator, err := captiongw.NewTranslator(new(captiongw.Server), ten, policy, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	s := &flowgw.Server{Check: f.srv.Check, Processor: translator}
	f.srv.Session = s.ServeSession
	f.srv.Flow = s.ServeFlow
	g := &groupCall{fixture: f, sessions: make(map[string]*flowgw.Session), subs: make(map[string]*flowgw.Link), ids: make(map[string]string)}
	for _, who := range []*stream.Identity{f.a, f.b, f.c} {
		peers := []string{f.a.ID()}
		if who == f.a {
			peers = []string{f.b.ID(), f.c.ID()}
		}
		token, err := (flowgw.Membership{Session: "chat", Peers: peers}).Issue(f.srv.Identity, who.ID(), time.Now().Add(time.Hour))
		if err != nil {
			f.t.Fatal(err)
		}
		client, err := flowgw.Join(f.ctx, f.dial(), node.DialOptions{Identity: who, Token: token.String()})
		if err != nil {
			f.t.Fatal(err)
		}
		g.sessions[who.ID()] = client
		f.t.Cleanup(func() { client.Close() })
	}
	src := routing.Source{Session: "chat", Origin: f.a.ID(), Track: "mic", Speaker: "alice", Utterance: "17"}
	g.up = flowgw.Permit{Topic: flowgw.Topic{Source: src, Info: routing.Info{Kind: routing.Captions, Language: "en"}}, Channel: "upload", Audience: []string{f.b.ID(), f.c.ID()}, Process: &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: payment}}
	tok, err := g.up.Issue(f.srv.Identity, f.a.ID(), time.Now().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	g.writer = node.DialOptions{Identity: f.a, Token: tok.String()}
	return g
}

func (g *groupCall) next(id *stream.Identity, kind string) flowgw.Event {
	g.t.Helper()
	e, err := g.sessions[id.ID()].Recv(g.ctx)
	if err != nil || e.Kind != kind {
		g.t.Fatalf("expected %s got %s %s %v", kind, e.Kind, e.Reason, err)
	}
	return e
}

func (g *groupCall) subscribe(b *stream.Identity, shared bool) {
	g.t.Helper()
	must := func(err error) {
		g.t.Helper()
		if err != nil {
			g.t.Fatal(err)
		}
	}
	down := flowgw.Permit{Topic: g.up.Topic, Channel: "out"}
	tok, err := down.Issue(g.srv.Identity, b.ID(), time.Now().Add(time.Hour))
	must(err)
	link, err := flowgw.Open(g.ctx, g.dial(), node.DialOptions{Identity: b, Token: tok.String()})
	must(err)
	g.t.Cleanup(func() { link.Close() })
	g.subs[b.ID()] = link
	srv := g.srv.Identity.ID()
	req := flowgw.Request{Demand: routing.Demand{Source: down.Topic.Source, Receiver: b.ID(), Want: down.Topic.Info}, Receive: flowgw.Resources{Channels: []flowgw.Channel{{ID: "out", Peer: srv, Info: down.Topic.Info}}}}
	id, err := g.sessions[b.ID()].Request(g.ctx, req)
	must(err)
	g.ids[b.ID()] = id
	if e := g.next(g.a, flowgw.Requested); e.ID != id {
		g.t.Fatal(e)
	}
	offer := flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{routing.Original(g.up.Topic.Source, g.up.Input())}, Channels: []flowgw.Channel{{ID: g.up.Channel, Peer: srv, Info: g.up.Input()}}}, Tokens: map[string]string{g.up.Channel: g.writer.Token}}
	must(g.sessions[g.a.ID()].Offer(g.ctx, id, offer))
	for _, who := range []*stream.Identity{g.a, b} {
		e := g.next(who, flowgw.Proposed)
		if e.ID != id || !slices.Equal(sequence(e.Path), []string{"mic", "upload", "live", "out"}) {
			g.t.Fatal(e)
		}
		must(g.sessions[who.ID()].Accept(g.ctx, id))
	}
	if e := g.next(g.a, flowgw.Ready); e.Shared != shared {
		g.t.Fatal(e)
	}
	g.next(b, flowgw.Ready)
}

func (g *groupCall) link(opts captiongw.FlowOptions) *captiongw.TranslationLink {
	g.t.Helper()
	link, err := captiongw.OpenFlowTranslation(g.ctx, g.dial(), g.writer, opts)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { link.Close() })
	return link
}
func (g *groupCall) read(b *stream.Identity) contract.Caption {
	g.t.Helper()
	frame, err := g.subs[b.ID()].Recv(g.ctx)
	if err != nil {
		g.t.Fatal(err)
	}
	c, err := captiongw.Decode(frame.Data)
	if err != nil {
		g.t.Fatal(err)
	}
	return c
}

func TestOneCallForTwoListeners(t *testing.T) {
	for _, pay := range []routing.Payment{routing.Service, routing.Delegated} {
		t.Run(string(pay), func(t *testing.T) {
			f := setup(t)
			var tenant *engine.Tenant
			var calls, grants *atomic.Int32
			policy := servicePolicy()
			policy.MaxConcurrent = 1
			opt := captiongw.FlowOptions{AllowVoice: true}
			if pay == routing.Delegated {
				var target contract.TranslationTarget
				target, opt.Tenant, calls, grants = geminiVendor(t, f)
				opt.Profile = "mine"
				policy.Service = nil
				policy.Delegated = map[string]contract.TranslationTarget{"live": target}
				tenant = testTenant(t, nil)
			} else {
				tenant, calls = dashTranslation(t, f)
			}
			g := f.group(tenant, policy, pay)
			g.subscribe(f.b, false)
			g.subscribe(f.c, true)
			if calls.Load() != 0 {
				t.Fatal("charged for negotiation")
			}
			opt.Expected = g.up
			wrong := opt
			wrong.Expected.Audience = []string{f.b.ID()}
			if _, err := captiongw.OpenFlowTranslation(f.ctx, f.dial(), g.writer, wrong); !errors.Is(err, stream.ErrForbidden) {
				t.Fatal("changed audience", err)
			}
			a := g.link(opt)
			if err := a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
				t.Fatal(err)
			}
			if err := a.End(f.ctx); err != nil {
				t.Fatal(err)
			}
			var id string
			for _, final := range []bool{false, true} {
				left, right := g.read(f.b), g.read(f.c)
				if left.ID == "" || left.ID != right.ID || id != "" && id != left.ID || left.Final != final || right.Final != final || left.Text != right.Text {
					t.Fatal(left, right)
				}
				id = left.ID
			}
			for _, b := range g.subs {
				if _, err := b.Recv(f.ctx); err != io.EOF {
					t.Fatal(err)
				}
			}
			if _, err := a.Wait(f.ctx); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || grants != nil && grants.Load() != 1 {
				t.Fatal("duplicate billing or grant")
			}
		})
	}
}

func TestLastListenerStopsSharedModel(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "hold")
	policy := servicePolicy()
	policy.MaxConcurrent = 1
	g := f.group(ten, policy, routing.Service)
	g.subscribe(f.b, false)
	a := g.link(captiongw.FlowOptions{Expected: g.up, AllowVoice: true})
	if err := a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if got := g.read(f.b); got.Final {
		t.Fatal(got)
	}
	// 已用满单次调用和并发上限。C 加入已有处理，不能申请第二个名额。
	g.subscribe(f.c, true)
	for _, who := range []*stream.Identity{f.b, f.c} {
		if err := g.sessions[who.ID()].Cancel(f.ctx, g.ids[who.ID()]); err != nil {
			t.Fatal(err)
		}
		if e := g.next(f.a, flowgw.Ended); e.ID != g.ids[who.ID()] {
			t.Fatal(e)
		}
		if who == f.b && len(ten.Sessions()) != 1 {
			t.Fatal("lost the model while another listener remained")
		}
	}
	if _, err := a.Wait(f.ctx); !errors.Is(err, node.ErrOffline) {
		t.Fatal(err)
	}
	if len(ten.Sessions()) != 0 {
		t.Fatal("orphaned model")
	}
}

func TestSharedTranslationKeepsFinalUsageOnAbort(t *testing.T) {
	for _, cause := range []string{"limit", "revoke"} {
		t.Run(cause, func(t *testing.T) {
			f := setup(t)
			ten := fakeTenant(t, "metered")
			g := f.group(ten, servicePolicy(), routing.Service)
			g.subscribe(f.b, false)
			g.subscribe(f.c, true)
			a := g.link(captiongw.FlowOptions{Expected: g.up, AllowVoice: true})
			if err := a.Send(f.ctx, make([]byte, 32000)); err != nil {
				t.Fatal(err)
			}
			for _, id := range []*stream.Identity{f.b, f.c} {
				if c := g.read(id); c.Final {
					t.Fatal("应先收到预览", c)
				}
			}
			wantErr := node.ErrLimit
			if cause == "limit" {
				if err := a.Send(f.ctx, []byte{1, 2}); err != nil {
					t.Fatal(err)
				}
			} else {
				tok, err := stream.ParseToken(g.writer.Token)
				if err != nil {
					t.Fatal(err)
				}
				f.rev.Revoke(tok.IDs()[0], tok.NotAfter())
				if n := f.srv.Recheck(); n != 1 {
					t.Fatal(n)
				}
				wantErr = stream.ErrRevoked
			}
			usage, err := a.Wait(f.ctx)
			if !errors.Is(err, wantErr) || usage == nil || *usage != (contract.Usage{InputTokens: 1, Requests: 1}) {
				t.Fatalf("用量或结束原因不符 %+v %v", usage, err)
			}
			for _, down := range g.subs {
				if _, err := down.Recv(f.ctx); !errors.Is(err, node.ErrOffline) {
					t.Fatal("接收方应只收到结束原因", err)
				}
			}
			if len(ten.Sessions()) != 0 {
				t.Fatal("模型未停止")
			}
		})
	}
}
