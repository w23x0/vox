package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// rvWorld：B 在路由器后面，只挂在常开节点 S 上（没有谁拿得到 B 的直连地址）；R 是 A 借的中继（A 直连 R）；
// A 的收字方配置是「经 S 牵线找 B」。
type rvWorld struct {
	a, r, b, s *stream.Identity
	aPath      string
	signalURL  string
	sigDown    atomic.Bool // 置位后 S 不再接新的牵线连接（已挂着的 B 不受影响）
	bIn        *inbox
	aTen       *engine.Tenant
	recv       contract.Receiver
	sigTokA    string // S 签给 A 的牵线凭证
	rModel     contract.Model
}

func newRVWorld(t *testing.T) *rvWorld { t.Helper(); return newRVWorldWith(t, 0, nil) }

// newRVWorldWith：ttl 是 A 交出去的委托有效期（0 用默认），tweak 改 B、R 的节点入口（可为 nil）。
func newRVWorldWith(t *testing.T, ttl time.Duration, tweak func(*nodegw.Server)) *rvWorld {
	t.Helper()
	dir := t.TempDir()
	w := &rvWorld{bIn: newInbox()}
	w.a, w.aPath = ident(t, dir, "a")
	w.r, _ = ident(t, dir, "r")
	w.b, _ = ident(t, dir, "b")
	w.s, _ = ident(t, dir, "s")

	rv := vnode.NewRendezvous(vnode.AcceptOptions{Identity: w.s})
	sh := nodegw.SignalHandler(rv)
	sig := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if w.sigDown.Load() {
			http.Error(rw, "down", http.StatusServiceUnavailable)
			return
		}
		sh.ServeHTTP(rw, r)
	}))
	t.Cleanup(sig.Close)
	w.signalURL = ws(sig.URL)

	newTenant := func(id string) *engine.Tenant {
		e := engine.New(nil)
		t.Cleanup(func() { e.Shutdown(context.Background()) })
		ten, err := e.AddTenant(engine.TenantConfig{ID: id, Profiles: map[string]engine.Profile{
			"echo": {Driver: "echo", Config: json.RawMessage(`{"delay_ms":10}`)},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return ten
	}
	// B：名单里只有 A（送字按来源机器判）；不开直连入口给别人，只挂在 S 上。
	bSrv := &nodegw.Server{Tenant: newTenant("b"), Identity: w.b, Inbox: w.bIn.fn, Admit: func(c vnode.Caller, req vnode.Request) error {
		who := c.ID
		if c.Origin != "" {
			who = c.Origin
		}
		if who != w.a.ID() {
			return errors.New("不在名单里")
		}
		return nil
	}}
	if tweak != nil {
		tweak(bSrv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go bSrv.Register(ctx, nodegw.RegisterOptions{URL: w.signalURL, Token: issueFor(t, w.s, stream.RightSignal, w.b), RTC: streamrtc.Config{Settings: loopback}})
	deadline := time.Now().Add(5 * time.Second)
	for !rv.Online(w.b.ID()) {
		if time.Now().After(deadline) {
			t.Fatal("B never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// R：A 直连它借模型；它替 A 推字时经 S 牵线连 B。
	rSrv := &nodegw.Server{Tenant: newTenant("r"), Identity: w.r, RTC: streamrtc.Config{Settings: loopback}}
	if tweak != nil {
		tweak(rSrv)
	}
	rh := httptest.NewServer(nodegw.Handler(rSrv))
	t.Cleanup(rh.Close)

	w.sigTokA = issueFor(t, w.s, stream.RightSignal, w.a)
	tokB := issueFor(t, w.b, stream.RightCall|stream.RightDeliver, w.a)
	recv, err := NewReceiver(ReceiverConfig{Rendezvous: w.signalURL, SignalToken: w.sigTokA, Token: tokB, Identity: w.aPath, DelegateTTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	w.recv = recv
	rCfg := cfg(t, map[string]any{"url": ws(rh.URL), "token": issueFor(t, w.r, stream.RightCall, w.a), "profile": "echo", "identity": w.aPath})
	if w.rModel, err = (Driver{}).Open(rCfg); err != nil {
		t.Fatal(err)
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	w.aTen, err = e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo", Config: json.RawMessage(`{"delay_ms":10}`)},
		"via-r": {Driver: "node", Config: rCfg},
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{"rendezvous": w.signalURL, "signal_token": w.sigTokA, "token": tokB, "profile": "echo", "identity": w.aPath})},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// B 只能牵线连到时三种走法都送到：A 本机调（A 经 S 点对点推给 B）、中继调（R 凭 A 往下分的牵线凭证经 S 点对点推给 B）、
// 交给 B 调（A 经 S 点对点把声音交给 B）。B 看到的都是「A 的字」，经谁送来如实。
func TestDeliverViaRendezvous(t *testing.T) {
	w := newRVWorld(t)
	for _, c := range []struct{ profile, node, via string }{
		{"local", "", ""},
		{"via-r", w.r.ID(), w.r.ID()},
		{"via-b", w.b.ID(), w.b.ID()},
	} {
		s, got, err := deliverTrip(t, w.aTen, c.profile, "你好"+c.profile, w.recv)
		if err != nil || got != "你好"+c.profile {
			t.Fatalf("%s: got %q err %v", c.profile, got, err)
		}
		if s.Info().Node != c.node {
			t.Fatalf("%s: info %+v", c.profile, s.Info())
		}
		d := w.bIn.wait(t)
		if d.err != nil || d.text != "你好"+c.profile || d.in.From != w.a.ID() || d.in.Via != c.via {
			t.Fatalf("%s: B got %+v", c.profile, d)
		}
	}
	// R 到 B 的链路留着：S 不再接新的牵线，R 照样推得到（每次调用只在已有链路上开一条通道）。
	w.sigDown.Store(true)
	if _, got, err := deliverTrip(t, w.aTen, "via-r", "再来", w.recv); err != nil || got != "再来" {
		t.Fatalf("via-r again: %q %v", got, err)
	}
	if d := w.bIn.wait(t); d.err != nil || d.text != "再来" || d.in.Via != w.r.ID() {
		t.Fatalf("B got %+v", d)
	}
}

// 选路要的「R 到 B」那一段：A 请 R 量，R 经牵线的点对点链路量到 B 的往返，在 welcome 里报回。
func TestProbeDeliverViaRendezvous(t *testing.T) {
	w := newRVWorld(t)
	d, err := w.recv.Delegate(w.r.ID())
	if err != nil {
		t.Fatal(err)
	}
	if d.URL != "" || d.Rendezvous != w.signalURL || d.SignalToken == "" {
		t.Fatalf("delegation %+v", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rtt, down, err := w.rModel.(contract.DeliverProber).ProbeDeliver(ctx, []contract.Delegation{d})
	if err != nil {
		t.Fatal(err)
	}
	if rtt <= 0 || down[w.b.ID()] <= 0 {
		t.Fatalf("rtt %v down %v", rtt, down)
	}
	// 交给 B 自己调时委托里不带牵线凭证（字不走网）。
	if self, err := w.recv.Delegate(w.b.ID()); err != nil || self.SignalToken != "" || self.Rendezvous != "" {
		t.Fatalf("self delegation %+v %v", self, err)
	}
}

// 给中继的牵线凭证只能连 B：连不了 S 上的别的节点，不能拿来把自己挂上去，别的机器拿着也用不了；
// A 自己那张（没限范围）照常能挂、能连。
func TestDelegatedSignalTokenLimits(t *testing.T) {
	w := newRVWorld(t)
	d, err := w.recv.Delegate(w.r.ID())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dialS := func() stream.Conn {
		c, err := streamws.Dial(ctx, w.signalURL)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	offer := []byte(`{"type":"offer","sdp":"x"}`)
	if _, err := vnode.Connect(ctx, dialS(), vnode.DialOptions{Identity: w.r, Token: d.SignalToken}, w.a.ID(), offer); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("connect to another node: %v", err)
	}
	if err := vnode.Register(ctx, dialS(), vnode.DialOptions{Identity: w.r, Token: d.SignalToken}, nil, nil); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("register with scoped token: %v", err)
	}
	if _, err := vnode.Connect(ctx, dialS(), vnode.DialOptions{Identity: w.b, Token: d.SignalToken}, w.b.ID(), offer); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("scoped token used by another machine: %v", err)
	}
	// 往下分出来的不晚于 A 的原凭证、只有牵线权限。
	sub, err := stream.ParseToken(d.SignalToken)
	if err != nil {
		t.Fatal(err)
	}
	orig, _ := stream.ParseToken(w.sigTokA)
	if sub.Rights() != stream.RightSignal|stream.RightProbe || sub.NotAfter().After(orig.NotAfter()) {
		t.Fatalf("sub rights %v not_after %v (orig %v)", sub.Rights(), sub.NotAfter(), orig.NotAfter())
	}
	// A 的收字方配置里那张没有牵线权限时，交给中继的委托生成失败（内核就不走这条路）。
	bad, err := NewReceiver(ReceiverConfig{Rendezvous: w.signalURL, SignalToken: issueFor(t, w.s, stream.RightProbe, w.a), Token: issueFor(t, w.b, stream.RightDeliver, w.a), Identity: w.aPath})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Delegate(w.r.ID()); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("delegate without signal right: %v", err)
	}
}
