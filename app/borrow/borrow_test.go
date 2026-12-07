package borrow

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/nodeentry"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/stream"

	_ "github.com/w23x0/Vox/drivers/echo"
)

// B 是开着节点入口的 App（真 TCP + WebSocket），A 在「经别的电脑」里加 B。
func TestDiscoverAndStore(t *testing.T) {
	dir := t.TempDir()
	b, _ := stream.LoadOrCreateIdentity(filepath.Join(dir, "b"))
	a, _ := stream.LoadOrCreateIdentity(filepath.Join(dir, "a"))
	stranger, _ := stream.NewIdentity()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}})
	if err != nil {
		t.Fatal(err)
	}
	h := nodeentry.New(nodeentry.Options{
		Identity: b, Revocations: filepath.Join(dir, "revoked"),
		Tenant: func() (*engine.Tenant, error) { return ten, nil },
		Save:   func(nodeentry.Settings) error { return nil }, Addr: "127.0.0.1:0",
	})
	t.Cleanup(h.Close)
	if _, err := h.SetOpen(true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Add(a.ID(), "A"); err != nil {
		t.Fatal(err)
	}
	tok, _ := h.Token(a.ID())
	ctx := context.Background()
	req := Request{Name: "B 的电脑", Addr: h.Addr(), Token: tok, Mine: true}

	got, err := Discover(ctx, req, a, filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != b.ID() || got.URL != "ws://"+h.Addr()+"/v1/node" || len(got.Profiles) != 1 || got.Profiles[0].Name != "echo" || !got.Mine {
		t.Fatalf("Discover = %+v", got)
	}

	// 出错时说人话。
	for _, c := range []struct {
		name string
		r    Request
		who  *stream.Identity
		want string
	}{
		{"没起名字", Request{Addr: h.Addr(), Token: tok}, a, "起个名字"},
		{"地址", Request{Name: "x", Addr: "ftp://x", Token: tok}, a, "地址"},
		{"凭证格式", Request{Name: "x", Addr: h.Addr(), Token: "abc"}, a, "凭证格式"},
		{"签给别人的", req, stranger, "不是签给本机"},
		{"本机自己签的", Request{Name: "x", Addr: h.Addr(), Token: tok}, b, "本机自己签"},
		{"连不上", Request{Name: "x", Addr: "127.0.0.1:1", Token: tok}, a, "连不上"},
	} {
		if _, err := Discover(ctx, c.r, c.who, ""); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：%v，应含 %q", c.name, err, c.want)
		}
	}
	// 被移出名单：对方拒绝。
	if _, err := h.Remove(a.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(ctx, req, a, ""); err == nil || !strings.Contains(err.Error(), "名单") {
		t.Errorf("移出名单后：%v", err)
	}

	// 存盘：Put 两次是更新同一条，重启后还在。
	path := filepath.Join(dir, "cfg", "app-borrow.json")
	s, err := Load(path)
	if err != nil || len(s.Status()) != 0 {
		t.Fatalf("空名单：%v", err)
	}
	if err := s.Put(got); err != nil {
		t.Fatal(err)
	}
	got.Name = "改名"
	if err := s.Put(got); err != nil {
		t.Fatal(err)
	}
	s2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st := s2.Status()
	if len(st) != 1 || st[0].Name != "改名" || len(st[0].Models) != 1 || st[0].Expires.IsZero() || st[0].Expired || s2.Name(b.ID()) != "改名" {
		t.Fatalf("Status = %+v", st)
	}
	if ms := s2.Machines(); len(ms) != 1 || ms[0].Token != tok {
		t.Fatalf("Machines = %+v", ms)
	}
	if err := s2.Remove(b.ID()); err != nil || len(s2.Status()) != 0 {
		t.Fatalf("Remove：%v", err)
	}
}
