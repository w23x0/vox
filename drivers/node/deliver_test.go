package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// relayNode 是一台中继：有 echo，开节点入口；streams 时也开流入口，能代送。
type relayNode struct {
	id  *stream.Identity
	url string // 节点调用入口
	tok *stream.Token
	srv *nodegw.Server
}

func newRelay(t *testing.T, name, echoCfg string, streams bool) *relayNode {
	t.Helper()
	id, _ := ident(t, t.TempDir(), name)
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: name, Profiles: map[string]engine.Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(echoCfg)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &nodegw.Server{Tenant: ten, Identity: id}
	if streams {
		srv.Streams = nodegw.NewStreamHost(id)
	}
	mux := http.NewServeMux()
	mux.Handle(nodegw.Path, nodegw.Handler(srv))
	mux.Handle(vnode.StreamPath, nodegw.StreamHandler(srv))
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return &relayNode{id: id, url: ws(hs.URL) + nodegw.Path, srv: srv}
}

// callTok 是这台签给 a 的调用凭证（同一台只签一次：听的人的「只能量」凭证要从 A 手里这张往下分）。
func (r *relayNode) callTok(t *testing.T, a *stream.Identity) *stream.Token {
	t.Helper()
	if r.tok != nil {
		return r.tok
	}
	tok, err := stream.Issue(r.id, stream.NodeAddr(r.id.PublicKey()), stream.Caveats{Rights: stream.RightCall, NotAfter: time.Now().Add(time.Hour), Holder: a.PublicKey(), Scope: []string{"echo"}})
	if err != nil {
		t.Fatal(err)
	}
	r.tok = tok
	return tok
}

// 送：A 选的中继把字直接写进 A 的字幕流，听的人 B 在中继上订阅、收到（加密流里由 A 把密钥包给 B）；
// A 自己的会话照样有输出。选：本机候选不参与；B 离两台中继一样近时，出字快的那台胜出。
// 撤销 B 之后 B 被踢掉、Listen 以撤销结束。
func TestDeliverToListener(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		t.Run(map[bool]string{true: "sealed", false: "plain"}[sealed], func(t *testing.T) { testDeliver(t, sealed) })
	}
}

func testDeliver(t *testing.T, sealed bool) {
	dir := t.TempDir()
	a, aPath := ident(t, dir, "a")
	b, _ := ident(t, dir, "b")
	fast := newRelay(t, "fast", `{}`, true)
	slow := newRelay(t, "slow", `{"delay_ms":150}`, true)
	nodeCfg := func(r *relayNode) engine.Profile {
		return engine.Profile{Driver: "node", Config: cfg(t, map[string]any{"url": r.url, "token": r.callTok(t, a).String(), "profile": "echo", "identity": aPath})}
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo"},
		"slow":  nodeCfg(slow),
		"fast":  nodeCfg(fast),
		"r":     {Route: &engine.RouteConfig{Candidates: []string{"local", "slow", "fast"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// 两台都先各调一次，A 有「出第一个字」的实测。
	for _, p := range []string{"slow", "fast"} {
		if _, got, err := roundTrip(t, ten, p, "热身"); err != nil || got != "热身" {
			t.Fatalf("%s: %q %v", p, got, err)
		}
	}

	host := stream.NewHost(stream.HostOptions{})
	t.Cleanup(host.Close)
	pub, err := host.Publish(a, stream.PublishOptions{Plain: !sealed})
	if err != nil {
		t.Fatal(err)
	}
	subTok, err := pub.Issue(stream.Caveats{Rights: stream.RightSubscribe, NotAfter: time.Now().Add(time.Hour), Holder: b.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	probe := func(r *relayNode) vnode.ListenRelay {
		pt, err := r.callTok(t, a).Attenuate(stream.Caveats{Rights: stream.RightProbe, Holder: b.PublicKey()})
		if err != nil {
			t.Fatal(err)
		}
		return vnode.ListenRelay{URL: r.url, Probe: pt.String()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	subscribed := make(chan string, 8)
	out := make(chan contract.Frame, 64)
	lerr := make(chan error, 1)
	go func() {
		lerr <- vnode.Listen(ctx, vnode.ListenOptions{
			Identity: b, Token: subTok.String(), Relays: []vnode.ListenRelay{probe(slow), probe(fast)}, ProbeEvery: time.Hour,
			OnSubscribe: func(relay string, err error) {
				if err == nil {
					subscribed <- relay
				}
			},
		}, out)
	}()

	// B 量过两台之后，A 量中继时能拿到 B 到它们的往返。
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := ten.Probe(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range res {
			if _, ok := r.Listeners[b.ID()]; ok && r.Relay {
				n++
			}
		}
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listener rtt never reported: %+v", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	s, err := ten.Open(ctx, engine.OpenOptions{Profile: "r", Mode: contract.Duplex, Deliver: vnode.Delivery(pub)})
	if err != nil {
		t.Fatal(err)
	}
	if info := s.Info(); info.Via != "fast" || info.Node != fast.id.ID() {
		t.Fatalf("picked %q (%s), want fast", info.Via, info.Node)
	}
	own := s.Subscribe(queue.Reliable, 64, contract.KindText)
	s.Start()
	select {
	case relay := <-subscribed:
		if relay != fast.url {
			t.Fatalf("B subscribed at %s, want %s", relay, fast.url)
		}
	case <-ctx.Done():
		t.Fatal("B never subscribed")
	}
	if sealed {
		// 中继自己和 B 都拿到了密钥。
		for pub.Members() < 2 {
			if ctx.Err() != nil {
				t.Fatalf("members = %d", pub.Members())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for _, w := range []string{"一", "二"} {
		if err := s.Send(ctx, contract.Text(w)); err != nil {
			t.Fatal(err)
		}
		for got := ""; got != w; {
			select {
			case f := <-out:
				if f.Kind == contract.KindText {
					got = string(f.Data)
				}
			case <-ctx.Done():
				t.Fatalf("B never got %q", w)
			}
		}
		if f := <-own.C(); string(f.Data) != w {
			t.Fatalf("A's own output %q, want %q", f.Data, w)
		}
	}

	// 撤销 B：中继上的订阅被踢掉，Listen 以撤销结束（不再到处找）。
	pub.RevokeToken(subTok)
	select {
	case err := <-lerr:
		if !errors.Is(err, stream.ErrRevoked) {
			t.Fatalf("listen after revoke: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("B not cut after revoke")
	}
	s.CloseInput()
	<-s.Done()
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
}

// 不能代送的：没开流入口的中继回 no_deliver，本机调的 profile 直接拒；都不算这条路坏了（不进冷却）。
// 路线里没有能代送的候选时开会话失败，而不是悄悄照常调。
func TestDeliverRefused(t *testing.T) {
	dir := t.TempDir()
	a, aPath := ident(t, dir, "a")
	plain := newRelay(t, "plain", `{}`, false)
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo"},
		"plain": {Driver: "node", Config: cfg(t, map[string]any{"url": plain.url, "token": plain.callTok(t, a).String(), "profile": "echo", "identity": aPath})},
		"r":     {Route: &engine.RouteConfig{Candidates: []string{"local", "plain"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	host := stream.NewHost(stream.HostOptions{})
	t.Cleanup(host.Close)
	pub, err := host.Publish(a, stream.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, p := range []string{"plain", "local"} {
		if _, err := ten.Open(ctx, engine.OpenOptions{Profile: p, Mode: contract.Duplex, Deliver: vnode.Delivery(pub)}); !errors.Is(err, contract.ErrNoDelivery) {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if c := candidate(t, ten, "r", "plain"); c.Failures != 0 {
		t.Fatalf("no_deliver counted as failure: %+v", c)
	}
	// 量过之后知道它不能代送，路线里就没有候选了。
	if _, err := ten.Probe(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := ten.Open(ctx, engine.OpenOptions{Profile: "r", Mode: contract.Duplex, Deliver: vnode.Delivery(pub)}); !errors.Is(err, engine.ErrNoRoute) {
		t.Fatalf("route: %v", err)
	}
	// 不代送时照常能用。
	if _, got, err := roundTrip(t, ten, "r", "照常"); err != nil || got != "照常" {
		t.Fatalf("plain call: %q %v", got, err)
	}
}
