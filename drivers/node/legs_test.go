package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

func candidate(t *testing.T, ten *engine.Tenant, route, profile string) engine.Candidate {
	t.Helper()
	for _, p := range ten.Profiles() {
		if p.Name != route || p.Route == nil {
			continue
		}
		for _, c := range p.Route.Candidates {
			if c.Profile == profile {
				return c
			}
		}
	}
	t.Fatalf("no candidate %s/%s", route, profile)
	return engine.Candidate{}
}

// 三段分开量：经 B 调一次后，A 记下 B 自己报的「出第一个字」（不含网络）；Probe 量出 A 到 B 的往返
// （直连和牵线后的点对点各一条）；B 在 list 里报它自己调 echo 的出字时间。
func TestLegsMeasured(t *testing.T) {
	const delay = 80 * time.Millisecond
	w := newWorld(t, `{"delay_ms":80}`)
	sigTok := w.issue(t, w.s, stream.RightSignal, w.a.PublicKey(), nil).String()
	ten := aTenant(t, w, map[string]engine.Profile{
		"local": {Driver: "echo", Config: []byte(`{"delay_ms":20}`)},
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{"url": w.nodeURL, "token": w.callTok(t).String(), "profile": "echo", "identity": w.aPath})},
		"via-p2p": {Driver: "node", Config: cfg(t, map[string]any{
			"rendezvous": w.signalURL, "signal_token": sigTok, "token": w.callTok(t).String(), "profile": "echo", "identity": w.aPath,
		})},
		"r": {Route: &engine.RouteConfig{Candidates: []string{"via-b", "via-p2p", "local"}}},
	})
	for _, p := range []string{"via-b", "via-p2p", "local"} {
		if _, got, err := roundTrip(t, ten, p, "你好"); err != nil || got != "你好" {
			t.Fatalf("%s: %q %v", p, got, err)
		}
	}
	for _, p := range []string{"via-b", "via-p2p"} {
		c := candidate(t, ten, "r", p)
		if c.ModelSamples != 1 || c.Model < delay || c.Model > delay+200*time.Millisecond {
			t.Fatalf("%s: model = %v (%d samples), want ≈ %v", p, c.Model, c.ModelSamples, delay)
		}
		if c.Latency < c.Model {
			t.Fatalf("%s: total %v < model %v", p, c.Latency, c.Model)
		}
		if _, ok := engine.LegsOf(c, nil); ok {
			t.Fatalf("%s: legs without rtt should be incomplete", p)
		}
	}
	if c := candidate(t, ten, "r", "local"); c.ModelSamples != 1 || c.Model < 20*time.Millisecond || c.RTTSamples != 0 {
		t.Fatalf("local: %+v", c)
	}

	res, err := ten.Probe(context.Background(), "r")
	if err != nil || len(res) != 2 {
		t.Fatalf("probe: %+v %v", res, err)
	}
	for _, r := range res {
		if r.Error != "" || r.RTT <= 0 || r.Node != w.b.ID() {
			t.Fatalf("probe result %+v", r)
		}
	}
	c := candidate(t, ten, "r", "via-b")
	if c.RTTSamples != 1 || c.RTT != res[0].RTT {
		t.Fatalf("rtt not recorded: %+v", c)
	}
	l, ok := engine.LegsOf(c, map[string]time.Duration{"listener": 40 * time.Millisecond})
	if !ok || l.Up != c.RTT/2 || l.Model != c.Model || l.Down["listener"] != 20*time.Millisecond || l.Total() != c.RTT/2+c.Model+20*time.Millisecond {
		t.Fatalf("legs = %+v ok=%v", l, ok)
	}
	if _, err := ten.Probe(context.Background(), "local"); !errors.Is(err, engine.ErrNothingToProbe) {
		t.Fatalf("probe local: %v", err)
	}

	// B 对外报自己调 echo 的出字时间（三次调用都由 B 调，至少两次样本）。
	conn, err := streamws.Dial(context.Background(), w.nodeURL)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := vnode.List(context.Background(), conn, vnode.DialOptions{Identity: w.a, Token: w.callTok(t).String()})
	if err != nil || len(ps) != 1 || ps[0].Latency == nil || ps[0].Latency.Samples < 2 || ps[0].Latency.FirstTextMS < delay.Milliseconds() {
		t.Fatalf("list latency: %+v %v", ps, err)
	}
}

// 往下分给别的机器的凭证：A 把调 B 的凭证分成「只能量」、绑定 C 的一张，再签来源证明（同 vnode.Delegate 的做法）。
// C 能 ping B（带 A 签的来源证明时 B 按 A 放行，不带时按 C 本人放行），但调不了模型；来源证明对不上、换一台机器拿着都不行。
func TestDelegatedProbe(t *testing.T) {
	w := newWorld(t, `{}`)
	c, _ := ident(t, t.TempDir(), "c")
	probe, err := w.callTok(t).Attenuate(stream.Caveats{Rights: stream.RightProbe, Holder: c.PublicKey(), NotAfter: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	d := contract.Delegation{Via: vnode.ViaProof(w.a, probe, c.PublicKey())}
	dial := func() stream.Conn {
		conn, err := streamws.Dial(context.Background(), w.nodeURL)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	ctx := context.Background()
	r, _, err := vnode.PingWith(ctx, dial(), vnode.DialOptions{Identity: c, Token: probe.String()}, 4, vnode.Request{Via: d.Via})
	if err != nil || len(r.RTTs) != 4 || r.Min() <= 0 || r.Median() < r.Min() {
		t.Fatalf("ping: %+v %v", r, err)
	}
	if _, err := vnode.Ping(ctx, dial(), vnode.DialOptions{Identity: c, Token: probe.String()}, 1); err != nil {
		t.Fatalf("ping without via proof: %v", err)
	}
	if _, _, err := vnode.PingWith(ctx, dial(), vnode.DialOptions{Identity: c, Token: probe.String()}, 1, vnode.Request{Via: []byte("bogus")}); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("ping with bad via proof: %v", err)
	}
	if _, err := vnode.Open(ctx, dial(), vnode.DialOptions{Identity: c, Token: probe.String()}, vnode.Request{Op: vnode.OpCall, Profile: "echo", Mode: contract.Unary}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("call with probe token: %v", err)
	}
	if _, err := vnode.Ping(ctx, dial(), vnode.DialOptions{Identity: w.a, Token: probe.String()}, 1); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("probe token used by another machine: %v", err)
	}
	// 别的节点（常开节点）签的凭证，地址不是 B，ping B 不行。
	if _, err := vnode.Ping(ctx, dial(), vnode.DialOptions{Identity: w.a, Token: w.issue(t, w.s, stream.RightSignal, w.a.PublicKey(), nil).String()}, 1); !errors.Is(err, stream.ErrWrongStream) {
		t.Fatalf("other node's token: %v", err)
	}
	if _, _, err := vnode.PingWith(ctx, dial(), vnode.DialOptions{Identity: c, Token: probe.String()}, vnode.MaxPingRounds+1, vnode.Request{Via: d.Via}); err == nil {
		t.Fatal("too many rounds accepted")
	}
}
