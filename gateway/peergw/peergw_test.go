package peergw

// 这些测试只用 echo / 测试 driver 和本机回环（stream.Pipe、本机 WebSocket），证明的是协议和选法的逻辑自洽；
// 没有跨真机、没有调真模型。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

type pair struct {
	tenA, tenB *engine.Tenant
	idA, idB   *stream.Identity
	token      string // A 签给 B 的 publish 凭证
	viewer     *Viewer
	srv        *nodegw.Server

	mu    sync.Mutex
	talks []*Talk
	got   chan *Talk
}

func newPair(t *testing.T, profA, profB map[string]engine.Profile) *pair {
	t.Helper()
	p := &pair{got: make(chan *Talk, 4)}
	var err error
	for _, x := range []**stream.Identity{&p.idA, &p.idB} {
		if *x, err = stream.NewIdentity(); err != nil {
			t.Fatal(err)
		}
	}
	tok, err := stream.Issue(p.idA, stream.NodeAddr(p.idA.PublicKey()), stream.Caveats{
		Rights: stream.RightTalk, NotAfter: time.Now().Add(time.Hour), Holder: p.idB.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.token = tok.String()
	for _, x := range []struct {
		ten   **engine.Tenant
		profs map[string]engine.Profile
	}{{&p.tenA, profA}, {&p.tenB, profB}} {
		e := engine.New(nil)
		t.Cleanup(func() { e.Shutdown(context.Background()) })
		if x.profs == nil {
			x.profs = map[string]engine.Profile{}
		}
		if *x.ten, err = e.AddTenant(engine.TenantConfig{ID: "t", Profiles: x.profs}); err != nil {
			t.Fatal(err)
		}
	}
	p.viewer = &Viewer{Target: "zh", OnTalk: func(tk *Talk) {
		p.got <- tk
	}}
	p.srv = &nodegw.Server{Tenant: p.tenA, Identity: p.idA, Talk: p.viewer.Serve}
	return p
}

// speak 用 stream.Pipe 连上 A 的节点入口（nodegw.Server.Serve → Viewer.Serve）。
func (p *pair) speak(t *testing.T, o SpeakOptions) (*Speaker, error, <-chan error) {
	t.Helper()
	a, b := stream.Pipe()
	served := make(chan error, 1)
	go func() { served <- p.srv.Serve(context.Background(), a) }()
	o.Identity, o.Token, o.Tenant = p.idB, p.token, p.tenB
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	s, err := Speak(ctx, b, o)
	return s, err, served
}

// waitText 从订阅里等到一条文字 want（跳过别的帧）。
func waitText(t *testing.T, c <-chan contract.Frame, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-c:
			if !ok {
				t.Fatalf("closed before %q", want)
			}
			if f.Kind == contract.KindText && string(f.Data) == want {
				return
			}
		case <-timeout:
			t.Fatalf("timeout waiting for %q", want)
		}
	}
}

func drain(t *testing.T, s *Speaker) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-s.Frames():
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("speaker frames not closed")
		}
	}
}

func echoProfile(cfg string) engine.Profile {
	return engine.Profile{Driver: "echo", Config: json.RawMessage(cfg)}
}

// 终点没允许替起点调：只能起点调，字幕发过去，A 的订阅方收到。
func TestSelfWhenPeerNotAllowed(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	s, err, served := p.speak(t, SpeakOptions{Profile: "live", Source: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != RouteSelf || !strings.Contains(s.Decision.Reason, "没允许") || s.Viewer != p.idA.ID() {
		t.Fatalf("decision %+v viewer %s", s.Decision, s.Viewer)
	}
	tk := <-p.got
	if tk.Caller != p.idB.ID() || tk.Decision != s.Decision || tk.Session.Info().Profile != "peer/"+p.idB.ID() {
		t.Fatalf("talk %+v info %+v", tk, tk.Session.Info())
	}
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	ctx := context.Background()
	for _, w := range []string{"hello", "world"} {
		if err := s.Send(ctx, contract.Text(w)); err != nil {
			t.Fatal(err)
		}
	}
	waitText(t, sub.C(), "hello")
	waitText(t, sub.C(), "world")
	waitText(t, s.Frames(), "hello") // 起点本机也看得到自己的输出
	if err := s.End(ctx); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if _, err := s.Result(); err != nil {
		t.Fatalf("result %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("viewer: %v", err)
	}
	<-tk.Session.Done()
	if err := tk.Session.Err(); err != nil {
		t.Fatalf("viewer session: %v", err)
	}
}

// Relay：本机已经在调模型，只把字幕转过去。对方允许用令牌也不测延迟、不另开会话，只转文字帧。
func TestRelayOnlyForwardsText(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true,"delay_ms":80}`)})
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Token: true} }
	s, err, served := p.speak(t, SpeakOptions{Relay: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != RouteSelf || s.Decision.Self != 0 || s.Decision.RTT != 0 {
		t.Fatalf("decision %s", s.Decision)
	}
	tk := <-p.got
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	ctx := context.Background()
	if err := s.Send(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, contract.Text("relayed")); err != nil {
		t.Fatal(err)
	}
	waitText(t, sub.C(), "relayed")
	if err := s.End(ctx); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if _, err := s.Result(); err != nil {
		t.Fatalf("result %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("viewer: %v", err)
	}
	if st := p.tenB.UpstreamLatency("p/live"); st.Samples != 0 {
		t.Fatalf("relay should not open sessions: %+v", st)
	}
}

// 起点到服务商慢、A 用起点的令牌更快：终点调；A 本机拿到结果，文字顺带发回起点。
func TestPeerWithTokenWhenFaster(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true,"delay_ms":80}`)})
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Token: true} }
	s, err, served := p.speak(t, SpeakOptions{Profile: "live", Text: true})
	if err != nil {
		t.Fatal(err)
	}
	d := s.Decision
	if d.Route != RoutePeer || d.Key != KeyToken || d.Self < 80*time.Millisecond || d.Peer <= 0 || d.Peer >= d.Self || d.RTT <= 0 {
		t.Fatalf("decision %s", d)
	}
	tk := <-p.got
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	ctx := context.Background()
	if err := s.Send(ctx, contract.Text("hi")); err != nil {
		t.Fatal(err)
	}
	waitText(t, sub.C(), "hi")
	waitText(t, s.Frames(), "hi")
	if err := s.End(ctx); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if _, err := s.Result(); err != nil {
		t.Fatalf("result %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("viewer: %v", err)
	}
	// 起点本机测过一次（探测），A 按同一个上游记了探测和真实调用。
	if st := p.tenB.UpstreamLatency("p/live"); st.Samples != 1 {
		t.Fatalf("speaker stats %+v", st)
	}
	if st := p.tenA.UpstreamLatency("p/live"); st.Samples != 2 {
		t.Fatalf("viewer stats %+v", st)
	}
	// 再来一次：两边的数据都还新，不再探测。
	s2, err, served2 := p.speak(t, SpeakOptions{Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	<-p.got
	s2.End(ctx)
	drain(t, s2)
	<-served2
	if st := p.tenB.UpstreamLatency("p/live"); st.Samples != 1 {
		t.Fatalf("speaker re-probed: %+v", st)
	}
	if st := p.tenA.UpstreamLatency("p/live"); st.Samples != 3 {
		t.Fatalf("viewer stats %+v", st)
	}
}

// A 到服务商更慢（A 之前真实调过，数据还新）：起点调。
func TestSelfWhenFaster(t *testing.T) {
	p := newPair(t,
		map[string]engine.Profile{"slow": echoProfile(`{"upstream":"p/live","ready":true,"delay_ms":120}`)},
		map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true,"delay_ms":10}`)})
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Token: true} }
	// A 本机真实调一次，顺手记下到 p/live 的延迟。
	ss, err := p.tenA.Open(context.Background(), engine.OpenOptions{Profile: "slow", Mode: contract.Duplex})
	if err != nil {
		t.Fatal(err)
	}
	sub := ss.Subscribe(queue.Reliable, 8)
	ss.Start()
	<-sub.C()
	ss.Cancel()
	<-ss.Done()

	s, err, served := p.speak(t, SpeakOptions{Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	d := s.Decision
	if d.Route != RouteSelf || d.Peer < 120*time.Millisecond || d.Self <= 0 || d.Self >= d.Peer {
		t.Fatalf("decision %s", d)
	}
	<-p.got
	s.End(context.Background())
	drain(t, s)
	<-served
	if st := p.tenA.UpstreamLatency("p/live"); st.Samples != 1 {
		t.Fatalf("viewer should not have probed: %+v", st)
	}
}

// 起点没有模型：只有 A 允许用自己的模型（A 出钱）时才能终点调。
func TestOwnKeyWhenSpeakerHasNoModel(t *testing.T) {
	p := newPair(t, map[string]engine.Profile{"mine": echoProfile(`{"upstream":"p/own","ready":true}`)}, nil)
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Own: "mine"} }
	s, err, served := p.speak(t, SpeakOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != RoutePeer || s.Decision.Key != KeyOwn {
		t.Fatalf("decision %s", s.Decision)
	}
	tk := <-p.got
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	s.Send(context.Background(), contract.Text("x"))
	waitText(t, sub.C(), "x")
	s.End(context.Background())
	drain(t, s)
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// 两条都走不了：起点没有模型，A 也没允许替他调。
func TestNoRoute(t *testing.T) {
	p := newPair(t, nil, nil)
	_, err, served := p.speak(t, SpeakOptions{})
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("want ErrNoRoute, got %v", err)
	}
	if err := <-served; err == nil {
		t.Fatal("viewer should fail too")
	}
}

// 起点不能骗 A 走 A 没允许的路（自己构造 start）。
func TestViewerRejectsDisallowedRoute(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	_, err, served := p.speak(t, SpeakOptions{Profile: "live", Force: RoutePeer})
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("speaker side: %v", err)
	}
	<-served

	a, b := stream.Pipe()
	go p.srv.Serve(context.Background(), a)
	ctx := context.Background()
	call, err := node.Open(ctx, b, node.DialOptions{Identity: p.idB, Token: p.token}, node.Request{Op: node.OpTalk, Params: json.RawMessage(`{"model":true,"driver":"echo","token":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	tc := call.Talk()
	tc.SendJSON(ctx, msg{T: tStart, Decision: &Decision{Route: RoutePeer, Key: KeyToken}})
	m, err := tc.Recv(ctx)
	if err != nil || !m.Done || !errors.Is(m.Err, node.ErrDenied) {
		t.Fatalf("want denied, got %+v %v", m, err)
	}
}

func TestDecide(t *testing.T) {
	ms := time.Millisecond
	for _, c := range []struct {
		name string
		in   choice
		want string // route / key，或 "err"
	}{
		{"peer faster", choice{selfOK: true, peerKey: KeyToken, self: 300 * ms, peer: 100 * ms, rtt: 150 * ms}, "peer/token"},
		{"symmetric channel", choice{selfOK: true, peerKey: KeyToken, self: 250 * ms, peer: 100 * ms, rtt: 150 * ms}, "peer/token"},
		{"tie keeps self", choice{selfOK: true, peerKey: KeyToken, self: 100 * ms, peer: 100 * ms, rtt: 1 * ms}, "self"},
		{"unknown keeps self", choice{selfOK: true, peerKey: KeyOwn, self: 300 * ms, rtt: 1 * ms}, "self"},
		{"no model", choice{selfWhy: "x", peerKey: KeyOwn}, "peer/own"},
		{"peer unavailable", choice{selfOK: true, peerWhy: "x", self: 900 * ms}, "self"},
		{"none", choice{selfWhy: "x", peerWhy: "y"}, "err"},
		{"force peer", choice{selfOK: true, peerKey: KeyToken, self: 1 * ms, peer: 900 * ms, rtt: 1 * ms, force: RoutePeer}, "peer/token"},
		{"force peer unavailable", choice{selfOK: true, peerWhy: "x", force: RoutePeer}, "err"},
		{"force self no model", choice{selfWhy: "x", peerKey: KeyOwn, force: RouteSelf}, "err"},
	} {
		d, err := decide(c.in)
		got := d.Route
		if d.Key != "" {
			got += "/" + d.Key
		}
		if err != nil {
			got = "err"
		}
		if got != c.want {
			t.Errorf("%s: got %s (%v), want %s", c.name, got, err, c.want)
		}
	}
}

// ---- 终点调时厂商断开：A 重新向起点要一张令牌再连 ----

// flaky 是测试 driver：能签 / 凭令牌打开；收到文字 "boom" 时以上游错误结束，别的原样回送。
type flakyDriver struct{}

var flakyIssued atomic.Int32

type flakyModel struct{}

func init() { contract.Register("peergw-flaky", flakyDriver{}) }

func (flakyDriver) Open(json.RawMessage) (contract.Model, error) { return flakyModel{}, nil }
func (flakyDriver) OpenToken(raw json.RawMessage) (contract.Model, error) {
	if string(raw) != `"flaky-token"` {
		return nil, errors.New("bad token")
	}
	return flakyModel{}, nil
}

func (flakyModel) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}, Upstream: "p/flaky"}
}

func (flakyModel) IssueToken(context.Context, contract.TokenOptions) (contract.ShortToken, error) {
	flakyIssued.Add(1)
	return contract.ShortToken{Config: json.RawMessage(`"flaky-token"`), ExpiresAt: time.Now().Add(time.Minute)}, nil
}

func (flakyModel) Run(ctx context.Context, c contract.Call) error {
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				return nil
			}
			if string(f.Data) == "boom" {
				return &contract.UpstreamError{Class: contract.UpstreamFailure, Message: "provider dropped the connection"}
			}
			if err := c.Out.Put(ctx, f); err != nil {
				return err
			}
		}
	}
}

func TestPeerReconnectAsksNewToken(t *testing.T) {
	old := retryBackoff
	retryBackoff = 10 * time.Millisecond
	t.Cleanup(func() { retryBackoff = old })
	p := newPair(t, nil, map[string]engine.Profile{"live": {Driver: "peergw-flaky"}})
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Token: true} }
	s, err, served := p.speak(t, SpeakOptions{Profile: "live", Force: RoutePeer})
	if err != nil {
		t.Fatal(err)
	}
	tk := <-p.got
	sub := tk.Session.Subscribe(queue.Reliable, 256)
	ctx := context.Background()
	s.Send(ctx, contract.Text("one"))
	waitText(t, sub.C(), "one")
	before := flakyIssued.Load()
	s.Send(ctx, contract.Text("boom"))
	// 重连的空当里送的会丢：一直送到 A 那边收到为止。
	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				s.Send(ctx, contract.Text("two"))
			}
		}
	}()
	waitText(t, sub.C(), "two")
	close(stop)
	if n := flakyIssued.Load() - before; n != 1 {
		t.Fatalf("tokens issued for the reconnect: %d, want 1", n)
	}
	s.End(ctx)
	drain(t, s)
	if err := <-served; err != nil {
		t.Fatalf("viewer: %v", err)
	}
	select {
	case <-tk.Session.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("viewer session still running")
	}
	if err := tk.Session.Err(); err != nil {
		t.Fatalf("viewer session survives the reconnect: %v", err)
	}
}

// 走真的 WebSocket（本机回环）：节点入口把 talk 交给 Viewer，撤销后进行中的 talk 被断开并带上原因。
func TestOverWebSocketAndRevoke(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	var revoked atomic.Bool
	tok, _ := stream.ParseToken(p.token)
	p.srv.Revoked = func(id stream.TokenID) bool { return revoked.Load() && id == tok.IDs()[0] }
	hs := httptest.NewServer(nodegw.Handler(p.srv))
	defer hs.Close()
	ctx := context.Background()
	conn, err := streamws.Dial(ctx, "ws"+strings.TrimPrefix(hs.URL, "http")+nodegw.Path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Speak(ctx, conn, SpeakOptions{Identity: p.idB, Token: p.token, Tenant: p.tenB, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	tk := <-p.got
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	s.Send(ctx, contract.Text("a"))
	waitText(t, sub.C(), "a")
	revoked.Store(true)
	if n := p.srv.Recheck(); n != 1 {
		t.Fatalf("recheck cut %d", n)
	}
	drain(t, s)
	if _, err := s.Result(); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("speaker result: %v", err)
	}
}

func TestVoiceAndTextNeedNotTakeTheSameTime(t *testing.T) {
	ms := time.Millisecond
	c := choice{selfOK: true, peerKey: KeyOwn, self: 90 * ms, peer: 10 * ms, rtt: 30 * ms}
	c.latency.Captions = routing.Delay{Duration: 10 * ms, Basis: routing.Measured}
	c.latency.Voice = routing.Delay{Duration: 150 * ms, Basis: routing.Measured}
	d, err := decide(c)
	if err != nil || d.Route != RouteSelf || !strings.Contains(d.Reason, "估算100ms") {
		t.Fatal(d, err)
	}
	c.latency.Voice.Duration = 2 * ms
	d, err = decide(c)
	if err != nil || d.Route != RoutePeer {
		t.Fatal(d, err)
	}
}

func TestEndToEndSamplesSkipProbes(t *testing.T) {
	p := newPair(t, nil, map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	p.viewer.Policy = func(node.Caller) Policy { return Policy{Token: true} }
	lat := Latency{Self: routing.Timing{First: routing.Delay{Duration: 5 * time.Millisecond, Basis: routing.Measured}}, Peer: routing.Timing{First: routing.Delay{Duration: 8 * time.Millisecond, Basis: routing.Measured}}}
	s, err, served := p.speak(t, SpeakOptions{Profile: "live", Latency: lat})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != RouteSelf || !strings.Contains(s.Decision.Reason, "实测5ms") {
		t.Fatal(s.Decision)
	}
	<-p.got
	s.End(context.Background())
	drain(t, s)
	<-served
	if p.tenA.UpstreamLatency("p/live").Samples != 0 || p.tenB.UpstreamLatency("p/live").Samples != 1 {
		t.Fatal("unexpected probe")
	}
}
