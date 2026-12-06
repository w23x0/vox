package borrow

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/nodeentry"
	"github.com/w23x0/Vox/contract"
	nodedrv "github.com/w23x0/Vox/drivers/node"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/queue"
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
	// 「把我说的话送过去」：凭证带送字权限才交给内核；刷新（再 Put）不丢开关；重启后还在。
	if !st[0].CanDeliver || st[0].Send {
		t.Fatalf("送字状态：%+v", st[0])
	}
	if cfgs, _ := s2.Receivers(); len(cfgs) != 0 {
		t.Fatal("没勾不该送")
	}
	if err := s2.SetSend(b.ID(), true); err != nil {
		t.Fatal(err)
	}
	if err := s2.Put(got); err != nil {
		t.Fatal(err)
	}
	s3, _ := Load(path)
	if cfgs, names := s3.Receivers(); len(cfgs) != 1 || cfgs[0].URL != got.URL || cfgs[0].Token != tok || names[0] != "改名" || !s3.Status()[0].Send {
		t.Fatalf("Receivers = %+v %v", cfgs, names)
	}
	if err := s2.SetSend("nobody", true); err == nil {
		t.Fatal("不在名单里的应报错")
	}
	if err := s2.Remove(b.ID()); err != nil || len(s2.Status()) != 0 {
		t.Fatalf("Remove：%v", err)
	}
}

// 两个 App：B 开节点入口、名单里允许 A 送字；A 借 B 的模型、勾了「把我说的话送过去」。
// A 说话时字到 B 的收件（这里 A 没有本机模型，由 B 调，字不走网直接进 B）；B 关掉开关后 A 再说话，B 不接。
func TestSendToBorrowed(t *testing.T) {
	dir := t.TempDir()
	b, _ := stream.LoadOrCreateIdentity(filepath.Join(dir, "b"))
	aPath := filepath.Join(dir, "a")
	a, _ := stream.LoadOrCreateIdentity(aPath)
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	bTen, err := e.AddTenant(engine.TenantConfig{ID: "b", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 4)
	inbox := func(in nodegw.Inbound) (func(contract.Frame) error, func(error)) {
		var sb strings.Builder
		return func(f contract.Frame) error {
				if f.Kind == contract.KindText {
					sb.Write(f.Data)
				}
				return nil
			}, func(err error) {
				end := "ok"
				if err != nil {
					end = err.Error()
				}
				got <- in.From + "|" + in.Via + "|" + sb.String() + "|" + end
			}
	}
	h := nodeentry.New(nodeentry.Options{
		Identity: b, Revocations: filepath.Join(dir, "revoked"),
		Tenant: func() (*engine.Tenant, error) { return bTen, nil },
		Save:   func(nodeentry.Settings) error { return nil }, Addr: "127.0.0.1:0", Inbox: inbox,
	})
	t.Cleanup(h.Close)
	if _, err := h.SetOpen(true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Add(a.ID(), "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.SetDeliver(a.ID(), true); err != nil {
		t.Fatal(err)
	}
	tok, _ := h.Token(a.ID())

	ent, err := Discover(context.Background(), Request{Name: "B", Addr: h.Addr(), Token: tok}, a, aPath)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := Load(filepath.Join(dir, "borrow.json"))
	if err := s.Put(ent); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSend(b.ID(), true); err != nil {
		t.Fatal(err)
	}
	profiles, mine, err := nodedrv.Merge(map[string]engine.Profile{}, s.Machines())
	if err != nil {
		t.Fatal(err)
	}
	aTen, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: profiles, MyMachines: mine})
	if err != nil {
		t.Fatal(err)
	}
	say := func(text string) error {
		cfgs, _ := s.Receivers()
		var recv []contract.Receiver
		for _, c := range cfgs {
			r, err := nodedrv.NewReceiver(c)
			if err != nil {
				t.Fatal(err)
			}
			recv = append(recv, r)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ss, err := aTen.Open(ctx, engine.OpenOptions{Profile: "echo", Mode: contract.Unary, Deliver: recv})
		if err != nil {
			return err
		}
		sub := ss.Subscribe(queue.Reliable, 64)
		ss.Start()
		_ = ss.Send(ctx, contract.Text(text))
		ss.CloseInput()
		for range sub.C() {
		}
		<-ss.Done()
		return ss.Err()
	}
	if err := say("你好"); err != nil {
		t.Fatal(err)
	}
	select {
	case g := <-got:
		if want := a.ID() + "|" + b.ID() + "|你好|ok"; g != want {
			t.Fatalf("B 收到 %q，要 %q", g, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B 没收到字")
	}
	if _, err := h.SetDeliver(a.ID(), false); err != nil {
		t.Fatal(err)
	}
	if err := say("再说一句"); err == nil || !strings.Contains(err.Error(), "送字") {
		t.Fatalf("B 关掉开关后应拒绝：%v", err)
	}
}
