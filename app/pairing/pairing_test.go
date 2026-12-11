package pairing

// 两套 Core（各自的机器身份、租户、节点入口）在本机回环上互加配对、互相说话。
// 只用 echo 模型和 127.0.0.1，证明的是配对、放行、两条走法、令牌交接、允许开关、撤销这些逻辑自洽；
// 没有跨真机、没有调真模型、没有测 NAT 和牵线节点打洞。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

type side struct {
	h     *Host
	id    *stream.Identity
	ten   *engine.Tenant
	saved Settings
	talks chan *peergw.Talk
	own   string // OwnProfile 的返回值
	mu    sync.Mutex
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func newSide(t *testing.T, name string, profiles map[string]engine.Profile) *side {
	t.Helper()
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	if profiles == nil {
		profiles = map[string]engine.Profile{}
	}
	ten, err := e.AddTenant(engine.TenantConfig{ID: "local", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	s := &side{id: id, ten: ten, talks: make(chan *peergw.Talk, 8)}
	port := freePort(t)
	s.h = New(Options{
		Identity: id, Revocations: filepath.Join(t.TempDir(), "revoked"),
		Tenant:     func() (*engine.Tenant, error) { return ten, nil },
		Save:       func(st Settings) error { s.mu.Lock(); s.saved = st; s.mu.Unlock(); return nil },
		Name:       name,
		Target:     func() string { return "zh" },
		OwnProfile: func() string { s.mu.Lock(); defer s.mu.Unlock(); return s.own },
		OnTalk:     func(_ Friend, tk *peergw.Talk) { s.talks <- tk },
		Addr:       "127.0.0.1:" + itoa(port),
	})
	t.Cleanup(s.h.Close)
	// 回环地址不会出现在本机网卡列表里，当「公网地址」写进配对码。
	if err := s.h.Configure(Config{Public: "127.0.0.1:" + itoa(port)}); err != nil {
		t.Fatal(err)
	}
	return s
}

func echoProfile(cfg string) engine.Profile {
	return engine.Profile{Driver: "echo", Config: json.RawMessage(cfg)}
}

// pairUp 让两边互相粘贴对方的配对码、都打开节点入口。
func pairUp(t *testing.T, a, b *side) {
	t.Helper()
	ca, err := a.h.Code()
	if err != nil {
		t.Fatal(err)
	}
	cb, err := b.h.Code()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.h.Add(cb, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.h.Add(ca, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.h.Hold())
	t.Cleanup(b.h.Hold())
}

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

func drain(t *testing.T, s *peergw.Speaker) {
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

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

// 配对码：带名字、地址、对方签的凭证；乱码、自己的码、被改过的码都拒绝。互加后名单里是对方配对码里的名字。
func TestCodeAndAdd(t *testing.T) {
	a := newSide(t, "小王的台式机", nil)
	b := newSide(t, "小李的笔记本", nil)
	ca, _ := a.h.Code()
	if !strings.HasPrefix(ca, codePrefix) {
		t.Fatalf("code %q", ca)
	}
	c, err := parseCode(ca[:20] + "\n  " + ca[20:]) // 粘贴时混进来的换行、空格不算
	if err != nil || c.ID != a.id.ID() || c.Name != "小王的台式机" || len(c.Addrs) == 0 {
		t.Fatalf("parse: %+v %v", c, err)
	}
	for name, bad := range map[string]string{
		"not a code": "hello",
		"truncated":  ca[:len(ca)-10],
	} {
		if _, err := b.h.Add(bad, ""); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := a.h.Add(ca, ""); err == nil {
		t.Fatal("own code accepted")
	}
	// 凭证不是配对码里那台机器签的：拒绝。
	cb, _ := b.h.Code()
	cc, _ := parseCode(cb)
	c.Invite = cc.Invite
	forged, _ := json.Marshal(c)
	if _, err := b.h.Add(codePrefix+b64(forged), ""); err == nil {
		t.Fatal("forged invite accepted")
	}
	f, err := b.h.Add(ca, "")
	if err != nil || f.Name != "小王的台式机" || f.AllowToken || f.AllowOwn {
		t.Fatalf("add: %+v %v", f, err)
	}
	// 再加一次 = 更新地址和凭证，名字和允许开关不变。
	on := true
	b.h.Update(a.id.ID(), Patch{AllowToken: &on})
	if _, err := b.h.Add(ca, "别的名字"); err != nil {
		t.Fatal(err)
	}
	st := b.h.Status()
	if len(st.Friends) != 1 || st.Friends[0].Name != "小王的台式机" || !st.Friends[0].AllowToken {
		t.Fatalf("status %+v", st.Friends)
	}
	b.mu.Lock()
	saved := b.saved
	b.mu.Unlock()
	if len(saved.Friends) != 1 || saved.Invite == "" || saved.Friends[0].Invite == "" {
		t.Fatalf("saved %+v", saved)
	}
	// 配对码里的凭证不随每次读配对码换：同一份配对码一直有效。
	if ca2, _ := a.h.Code(); ca2 != ca {
		t.Fatal("code changed")
	}
}

// 默认两个允许都关：B 说话只能起点调，字幕到 A 的 OnTalk。
func TestSelfByDefault(t *testing.T) {
	a := newSide(t, "A", nil)
	b := newSide(t, "B", map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	pairUp(t, a, b)
	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != peergw.RouteSelf {
		t.Fatalf("decision %s", s.Decision)
	}
	tk := <-a.talks
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	if st := b.h.Status(); !st.Friends[0].Speaking || st.Friends[0].Route != "本机调" {
		t.Fatalf("speaker status %+v", st.Friends[0])
	}
	if st := a.h.Status(); st.Friends[0].Listening != 1 {
		t.Fatalf("viewer status %+v", st.Friends[0])
	}
	s.Send(context.Background(), contract.Text("你好"))
	waitText(t, sub.C(), "你好")
	s.End(context.Background())
	drain(t, s)
	b.h.Untrack(s)
	if st := b.h.Status(); st.Friends[0].Speaking {
		t.Fatal("still speaking")
	}
}

// A 允许用 B 的令牌：B 到服务商慢时由 A 调（B 出钱），A 本机拿到结果。
// 关掉这个允许时，正在按它替 B 调的连接立即断开。
func TestTokenRouteAndSwitchOff(t *testing.T) {
	a := newSide(t, "A", nil)
	b := newSide(t, "B", map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true,"delay_ms":80}`)})
	pairUp(t, a, b)
	on, off := true, false
	if err := a.h.Update(b.id.ID(), Patch{AllowToken: &on}); err != nil {
		t.Fatal(err)
	}
	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Route != peergw.RoutePeer || s.Decision.Key != peergw.KeyToken {
		t.Fatalf("decision %s", s.Decision)
	}
	if got := b.h.Status().Friends[0].Route; got != "A 调（用我的额度）" {
		t.Fatalf("route %q", got)
	}
	tk := <-a.talks
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	s.Send(context.Background(), contract.Text("hi"))
	waitText(t, sub.C(), "hi")
	if err := a.h.Update(b.id.ID(), Patch{AllowToken: &off}); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if _, err := s.Result(); err == nil || !strings.Contains(err.Error(), "允许") {
		t.Fatalf("result %v", err)
	}
}

// B 没有模型：只有 A 允许用自己的额度时才能说；没允许就没有走法。
func TestOwnRoute(t *testing.T) {
	a := newSide(t, "A", map[string]engine.Profile{"mine": echoProfile(`{"upstream":"p/own","ready":true}`)})
	b := newSide(t, "B", nil)
	pairUp(t, a, b)
	if _, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten}); !errors.Is(err, peergw.ErrNoRoute) {
		t.Fatalf("want no route, got %v", err)
	}
	on := true
	a.h.Update(b.id.ID(), Patch{AllowOwn: &on})
	a.mu.Lock()
	a.own = "mine"
	a.mu.Unlock()
	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten})
	if err != nil {
		t.Fatal(err)
	}
	if s.Decision.Key != peergw.KeyOwn || describe(s.Decision, "A") != "A 调（用 A 的额度）" {
		t.Fatalf("decision %s", s.Decision)
	}
	tk := <-a.talks
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	s.Send(context.Background(), contract.Text("x"))
	waitText(t, sub.C(), "x")
	s.End(context.Background())
	drain(t, s)
}

// 只有一边加了：没加的那边不放行。移出名单立即断开，之后再连被拒。关掉入口（插件停了）也断开。
func TestOneSidedRemoveAndRelease(t *testing.T) {
	a := newSide(t, "A", nil)
	b := newSide(t, "B", map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	ca, _ := a.h.Code()
	b.h.Add(ca, "") // 只有 B 加了 A
	releaseA := a.h.Hold()
	defer releaseA()
	if _, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("one-sided: %v", err)
	}
	cb, _ := b.h.Code()
	a.h.Add(cb, "")

	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	<-a.talks
	if err := a.h.Remove(b.id.ID()); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if _, err := s.Result(); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("after remove: %v", err)
	}
	if _, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("after remove, reconnect: %v", err)
	}

	a.h.Add(cb, "")
	s, err = b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	<-a.talks
	releaseA()
	drain(t, s)
	if _, err := s.Result(); err == nil {
		t.Fatal("still talking after the entry closed")
	}
	if a.h.Status().Listening {
		t.Fatal("still listening")
	}
	if _, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"}); err == nil || !strings.Contains(err.Error(), "连不上") {
		t.Fatalf("entry closed: %v", err)
	}
}

// 本机移出对方：本机正在对 TA 说的话也停掉。
func TestRemoveStopsOutgoing(t *testing.T) {
	a := newSide(t, "A", nil)
	b := newSide(t, "B", map[string]engine.Profile{"live": echoProfile(`{"upstream":"p/live","ready":true}`)})
	pairUp(t, a, b)
	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Tenant: b.ten, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	<-a.talks
	b.h.Remove(a.id.ID())
	drain(t, s)
}

// Relay（流水线还开着本机输出）：固定起点调，只转字幕。
func TestRelay(t *testing.T) {
	a := newSide(t, "A", nil)
	b := newSide(t, "B", nil)
	pairUp(t, a, b)
	on := true
	a.h.Update(b.id.ID(), Patch{AllowToken: &on})
	s, err := b.h.Talk(ctx(t), a.id.ID(), peergw.SpeakOptions{Relay: true})
	if err != nil {
		t.Fatal(err)
	}
	tk := <-a.talks
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	s.Send(context.Background(), contract.Text("译文"))
	waitText(t, sub.C(), "译文")
	s.End(context.Background())
	drain(t, s)
	if _, err := s.Result(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigure(t *testing.T) {
	a := newSide(t, "A", nil)
	for _, bad := range []Config{{Port: 80}, {Public: "http://x:1"}, {Rendezvous: "nope"}, {Rendezvous: "ws://rv/v1/node/signal", RendezvousToken: "junk"}} {
		if err := a.h.Configure(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if err := a.h.Configure(Config{Port: DefaultPort, Public: "example.org:9000"}); err != nil {
		t.Fatal(err)
	}
	st := a.h.Status()
	if st.Config.Port != DefaultPort || st.Config.Public != "ws://example.org:9000/v1/node" || st.Addrs[len(st.Addrs)-1] != st.Config.Public {
		t.Fatalf("status %+v", st)
	}
	c, _ := parseCode(st.Code)
	if c.Addrs[len(c.Addrs)-1] != "ws://example.org:9000/v1/node" {
		t.Fatalf("code addrs %v", c.Addrs)
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
