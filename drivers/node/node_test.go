package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"

	_ "github.com/w23x0/Vox/drivers/echo"
)

func loopback(se *webrtc.SettingEngine) {
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
}

func init() { testRTCSettings = loopback }

type world struct {
	s, b, a   *stream.Identity
	aPath     string
	nodeURL   string
	signalURL string
	bTenant   *engine.Tenant
	revoked   string
	cancel    context.CancelFunc
}

func ident(t *testing.T, dir, name string) (*stream.Identity, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	id, err := stream.LoadOrCreateIdentity(p)
	if err != nil {
		t.Fatal(err)
	}
	return id, p
}

func ws(u string) string { return "ws" + strings.TrimPrefix(u, "http") }

// 起一个常开节点 S 和一个被调节点 B（B 有 echo，并挂在 S 上）。
func newWorld(t *testing.T, bEcho string) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{}
	w.s, _ = ident(t, dir, "s")
	w.b, _ = ident(t, dir, "b")
	w.a, w.aPath = ident(t, dir, "a")
	w.revoked = filepath.Join(dir, "revoked")

	rv := vnode.NewRendezvous(vnode.AcceptOptions{Identity: w.s})
	sig := httptest.NewServer(nodegw.SignalHandler(rv))
	t.Cleanup(sig.Close)
	w.signalURL = ws(sig.URL)

	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "b", Profiles: map[string]engine.Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(bEcho)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.bTenant = ten
	srv := &nodegw.Server{Tenant: ten, Identity: w.b, Revoked: nodegw.NewRevocationFile(w.revoked).Revoked}
	nh := httptest.NewServer(nodegw.Handler(srv))
	t.Cleanup(nh.Close)
	w.nodeURL = ws(nh.URL)

	sigTok := w.issue(t, w.s, stream.RightSignal, w.b.PublicKey(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	t.Cleanup(cancel)
	go srv.Register(ctx, nodegw.RegisterOptions{URL: w.signalURL, Token: sigTok.String(), RTC: streamrtc.Config{Settings: loopback}})
	deadline := time.Now().Add(5 * time.Second)
	for !rv.Online(w.b.ID()) {
		if time.Now().After(deadline) {
			t.Fatal("B never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return w
}

func (w *world) issue(t *testing.T, owner *stream.Identity, r stream.Rights, holder []byte, scope []string) *stream.Token {
	t.Helper()
	tok, err := stream.Issue(owner, stream.NodeAddr(owner.PublicKey()), stream.Caveats{Rights: r, NotAfter: time.Now().Add(time.Hour), Holder: holder, Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (w *world) callTok(t *testing.T) *stream.Token {
	return w.issue(t, w.b, stream.RightCall, w.a.PublicKey(), []string{"echo"})
}

func roundTrip(t *testing.T, ten *engine.Tenant, profile, text string) (engine.SessionInfo, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := ten.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Unary})
	if err != nil {
		return engine.SessionInfo{}, "", err
	}
	sub := s.Subscribe(queue.Reliable, 64)
	s.Start()
	_ = s.Send(ctx, contract.Text(text))
	s.CloseInput()
	var got string
	for f := range sub.C() {
		if f.Kind == contract.KindText {
			got += string(f.Data)
		}
	}
	<-s.Done()
	return s.Info(), got, s.Err()
}

func aTenant(t *testing.T, w *world, profiles map[string]engine.Profile) *engine.Tenant {
	t.Helper()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", MyMachines: []string{w.b.ID()}, Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

func cfg(t *testing.T, v map[string]any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A 经常开节点牵线，点对点连到 B，通过 B 调 echo；会话信息里有 B 的 ID 和安全等级。
func TestCallViaRendezvousP2P(t *testing.T) {
	w := newWorld(t, `{"upstream":"p/x","usage":{"input_tokens":2}}`)
	ten := aTenant(t, w, map[string]engine.Profile{
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{
			"rendezvous": w.signalURL, "signal_token": w.issue(t, w.s, stream.RightSignal, w.a.PublicKey(), nil).String(),
			"token": w.callTok(t).String(), "profile": "echo", "identity": w.aPath,
		})},
	})
	for i := range 3 { // 后两次复用同一条点对点链路
		info, got, err := roundTrip(t, ten, "via-b", "你好")
		if err != nil || got != "你好" {
			t.Fatalf("call %d: got %q err %v", i, got, err)
		}
		if info.Node != w.b.ID() || info.Security != contract.SecurityOwn || info.Upstream != "p/x" {
			t.Fatalf("info = %+v", info)
		}
	}
	m := ten.Profiles()[0]
	if m.Spec == nil || m.Spec.Node != w.b.ID() || m.Spec.Upstream != "p/x" {
		t.Fatalf("spec = %+v", m.Spec)
	}
}

// 直连 B 的节点入口；凭证被撤销后调用被拒，路线退回直连本机。
func TestDirectAndRevokeFallback(t *testing.T) {
	w := newWorld(t, `{}`)
	tok := w.callTok(t)
	ten := aTenant(t, w, map[string]engine.Profile{
		"direct": {Driver: "echo", Config: json.RawMessage(`{"delay_ms":30}`)},
		"via-b":  {Driver: "node", Config: cfg(t, map[string]any{"url": w.nodeURL, "token": tok.String(), "profile": "echo", "identity": w.aPath})},
		"r":      {Route: &engine.RouteConfig{Candidates: []string{"via-b", "direct"}}},
	})
	info, got, err := roundTrip(t, ten, "r", "hi")
	if err != nil || got != "hi" || info.Via != "via-b" || info.Node != w.b.ID() {
		t.Fatalf("first: %+v %q %v", info, got, err)
	}
	ids := tok.IDs()
	if err := nodegw.AppendRevocation(w.revoked, ids[len(ids)-1], "test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // 撤销名单每秒最多重读一次
	if _, _, err := roundTrip(t, ten, "via-b", "hi"); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("revoked: err = %v", err)
	}
	info, got, err = roundTrip(t, ten, "r", "hi")
	if err != nil || got != "hi" || info.Via != "direct" || info.Security != contract.SecurityDirect {
		t.Fatalf("fallback: %+v %q %v", info, got, err)
	}
}

// 牵线时目标不在线：准备失败，换路。
func TestOfflineTarget(t *testing.T) {
	w := newWorld(t, `{}`)
	w.cancel() // B 下线
	deadline := time.Now().Add(5 * time.Second)
	ten := aTenant(t, w, map[string]engine.Profile{
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{
			"rendezvous": w.signalURL, "signal_token": w.issue(t, w.s, stream.RightSignal, w.a.PublicKey(), nil).String(),
			"token": w.callTok(t).String(), "profile": "echo", "identity": w.aPath,
		})},
	})
	for {
		_, _, err := roundTrip(t, ten, "via-b", "x")
		if errors.Is(err, vnode.ErrOffline) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("err = %v, want ErrOffline", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 常开节点偷换 SDP 想夹在中间：点对点能连上（连的是它），但调用握手的通道绑定对不上，A 拒绝。
func TestSignalMITMDetected(t *testing.T) {
	dir := t.TempDir()
	b, _ := ident(t, dir, "b")
	a, _ := ident(t, dir, "a")
	e := engine.New(nil)
	defer e.Shutdown(context.Background())
	ten, _ := e.AddTenant(engine.TenantConfig{ID: "b", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}})
	srv := &nodegw.Server{Tenant: ten, Identity: b}
	rtc := streamrtc.Config{Settings: loopback}

	// 「中间人」：对 A 扮成 B，对 B 扮成 A，两边各建一条链路，把通道对接起来转发原始消息。
	ctx := context.Background()
	bg := ctx // 信令函数的 ctx 在建链后就取消了，链路上的连接不能用它
	bLink, err := streamrtc.DialLink(ctx, rtc, func(ctx context.Context, offer []byte) ([]byte, error) {
		_, ans, err := streamrtc.AcceptLink(ctx, rtc, offer, func(c stream.Conn) { srv.Serve(bg, c) })
		return ans, err
	})
	if err != nil {
		t.Fatal(err)
	}
	aLink, err := streamrtc.DialLink(ctx, rtc, func(ctx context.Context, offer []byte) ([]byte, error) {
		_, ans, err := streamrtc.AcceptLink(ctx, rtc, offer, func(fromA stream.Conn) {
			toB, err := bLink.Open(bg)
			if err != nil {
				fromA.Close()
				return
			}
			go pipe(fromA, toB)
			pipe(toB, fromA)
		})
		return ans, err
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := aLink.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := stream.Issue(b, stream.NodeAddr(b.PublicKey()), stream.Caveats{Rights: stream.RightCall, NotAfter: time.Now().Add(time.Hour)})
	_, err = vnode.Open(ctx, conn, vnode.DialOptions{Identity: a, Token: tok.String()}, vnode.Request{Op: vnode.OpCall, Profile: "echo", Mode: contract.Unary})
	if !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("err = %v, want ErrHolder (channel binding mismatch)", err)
	}
}

func pipe(from, to stream.Conn) {
	defer to.Close()
	for {
		m, err := from.Recv(context.Background())
		if err != nil {
			return
		}
		if to.Send(context.Background(), m) != nil {
			return
		}
	}
}
