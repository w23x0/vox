package shortcuts

// 协议层测试：自己起一个私有 dbus-daemon（不带任何服务激活目录，不会拉起真的 portal，也碰不到用户的 session bus），
// 在上面挂一个假 portal，验证请求 / 应答、a(sa{sv}) 解析、按下 / 松开信号的分发，以及各种「不支持」的降级。
// 和真 KDE portal 的联调见 sandbox_linux_test.go。

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// privateBus 起一个私有 session bus，把 DBUS_SESSION_BUS_ADDRESS 指过去。
func privateBus(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("没有 dbus-daemon")
	}
	// 不用 t.TempDir：子测试名会让路径超过 unix socket 的 108 字节上限。
	dir, err := os.MkdirTemp("", "voxbus")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	conf := filepath.Join(dir, "bus.conf")
	sock := filepath.Join(dir, "bus")
	err = os.WriteFile(conf, []byte(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig><type>session</type><listen>unix:path=`+sock+`</listen><auth>EXTERNAL</auth>
<policy context="default"><allow send_destination="*" eavesdrop="true"/><allow eavesdrop="true"/><allow own="*"/></policy>
</busconfig>`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--config-file="+conf, "--nofork", "--print-address")
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	addr = strings.TrimSpace(addr)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)
	return addr
}

// fakePortal 是最小的 GlobalShortcuts 实现：Bind 直接按请求回绑定（给每个动作一个假按键）。
type fakePortal struct {
	conn    *dbus.Conn
	version uint32
	gs      bool // 带不带 GlobalShortcuts 接口
	mu      sync.Mutex
	session dbus.ObjectPath
	bound   []entry
}

type entry struct {
	ID    string
	Props map[string]dbus.Variant
}

func (f *fakePortal) reqPath(sender dbus.Sender, opts map[string]dbus.Variant) dbus.ObjectPath {
	tok, _ := opts["handle_token"].Value().(string)
	s := strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_")
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + s + "/" + tok)
}

func (f *fakePortal) respond(path dbus.ObjectPath, code uint32, results map[string]dbus.Variant) {
	go func() {
		time.Sleep(20 * time.Millisecond) // 方法返回之后再应答，和真 portal 一样
		_ = f.conn.Emit(path, ifaceRequest+".Response", code, results)
	}()
}

func (f *fakePortal) CreateSession(sender dbus.Sender, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	p := f.reqPath(sender, opts)
	st, _ := opts["session_handle_token"].Value().(string)
	s := strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_")
	f.mu.Lock()
	f.session = dbus.ObjectPath("/org/freedesktop/portal/desktop/session/" + s + "/" + st)
	sess := f.session
	f.mu.Unlock()
	f.respond(p, 0, map[string]dbus.Variant{"session_handle": dbus.MakeVariant(string(sess))})
	return p, nil
}

func (f *fakePortal) BindShortcuts(sender dbus.Sender, session dbus.ObjectPath, list []entry, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	p := f.reqPath(sender, opts)
	out := make([]entry, 0, len(list))
	for _, e := range list {
		if _, ok := e.Props["preferred_trigger"]; ok {
			return "", dbus.MakeFailedError(errors.New("不该预设按键"))
		}
		out = append(out, entry{e.ID, map[string]dbus.Variant{
			"description":         e.Props["description"],
			"trigger_description": dbus.MakeVariant("Ctrl+Alt+" + strings.ToUpper(e.ID[:1])),
		}})
	}
	f.mu.Lock()
	f.bound = out
	f.mu.Unlock()
	if parent == "cancel" {
		f.respond(p, 1, map[string]dbus.Variant{})
	} else {
		f.respond(p, 0, map[string]dbus.Variant{"shortcuts": dbus.MakeVariant(out)})
	}
	return p, nil
}

func (f *fakePortal) ListShortcuts(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	p := f.reqPath(sender, opts)
	f.mu.Lock()
	out := f.bound
	f.mu.Unlock()
	f.respond(p, 0, map[string]dbus.Variant{"shortcuts": dbus.MakeVariant(out)})
	return p, nil
}

type fakeProps struct{ f *fakePortal }

func (p fakeProps) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	if p.f.gs && iface == ifaceGS && prop == "version" {
		return dbus.MakeVariant(p.f.version), nil
	}
	return dbus.Variant{}, &dbus.Error{Name: "org.freedesktop.DBus.Error.InvalidArgs", Body: []any{"no such interface"}}
}

func startFake(t *testing.T, withGS bool) *fakePortal {
	t.Helper()
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	f := &fakePortal{conn: conn, version: 1, gs: withGS}
	if withGS {
		if err := conn.Export(f, portalPath, ifaceGS); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Export(fakeProps{f}, portalPath, "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	if r, err := conn.RequestName(portalBus, 0); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("占名失败：%v %v", r, err)
	}
	return f
}

func TestBindAndEvents(t *testing.T) {
	privateBus(t)
	f := startFake(t, true)

	events := make(chan Event, 4)
	changed := make(chan []Shortcut, 1)
	p, err := Open(Options{AppID: "io.github.w23x0.vox", OnEvent: func(e Event) { events <- e }, OnChanged: func(l []Shortcut) { changed <- l }})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Registered() == nil {
		t.Error("假 portal 没有 Registry 接口，Registered 应报错")
	}
	if p.CanConfigure() {
		t.Error("版本 1 不该能 Configure")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if l, err := p.List(ctx); err != nil || len(l) != 0 {
		t.Fatalf("没会话时 List 应为空：%v %v", l, err)
	}
	got, err := p.Bind(ctx, []Shortcut{{ID: "listen", Description: "听"}, {ID: "overlay", Description: "悬浮"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "listen" || got[0].Description != "听" || got[0].Trigger != "Ctrl+Alt+L" {
		t.Fatalf("绑定结果不对：%+v", got)
	}
	if l, err := p.List(ctx); err != nil || len(l) != 2 || l[1].Trigger != "Ctrl+Alt+O" {
		t.Fatalf("List 不对：%+v %v", l, err)
	}

	f.mu.Lock()
	sess := f.session
	f.mu.Unlock()
	// 别的会话的信号不该收到。
	_ = f.conn.Emit(portalPath, ifaceGS+".Activated", dbus.ObjectPath("/org/freedesktop/portal/desktop/session/x/y"), "listen", uint64(1), map[string]dbus.Variant{})
	_ = f.conn.Emit(portalPath, ifaceGS+".Activated", sess, "overlay", uint64(2), map[string]dbus.Variant{})
	_ = f.conn.Emit(portalPath, ifaceGS+".Deactivated", sess, "overlay", uint64(3), map[string]dbus.Variant{})
	for _, want := range []Event{{"overlay", true}, {"overlay", false}} {
		select {
		case e := <-events:
			if e != want {
				t.Fatalf("事件 %+v，期望 %+v", e, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("没收到 %+v", want)
		}
	}
	_ = f.conn.Emit(portalPath, ifaceGS+".ShortcutsChanged", sess, []entry{{"listen", map[string]dbus.Variant{"trigger_description": dbus.MakeVariant("F9")}}})
	select {
	case l := <-changed:
		if len(l) != 1 || l[0].Trigger != "F9" {
			t.Fatalf("ShortcutsChanged 解析不对：%+v", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没收到 ShortcutsChanged")
	}
	if err := p.Configure(ctx, "", ""); err == nil {
		t.Error("版本 1 上 Configure 应报错")
	}
}

func TestBindCancelled(t *testing.T) {
	privateBus(t)
	startFake(t, true)
	p, err := Open(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := p.Bind(ctx, []Shortcut{{ID: "a", Description: "a"}}, "cancel"); !errors.Is(err, ErrCancelled) {
		t.Fatalf("应为 ErrCancelled，实际 %v", err)
	}
}

// 降级：没有 session bus、bus 上没有 portal、portal 不带 GlobalShortcuts，都应很快返回 ErrUnsupported。
func TestUnsupported(t *testing.T) {
	t.Run("没有 session bus", func(t *testing.T) {
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+t.TempDir()+"/no-such-bus")
		if _, err := Open(Options{}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("应为 ErrUnsupported，实际 %v", err)
		}
	})
	t.Run("没有 portal", func(t *testing.T) {
		privateBus(t)
		if _, err := Open(Options{AppID: "x.y"}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("应为 ErrUnsupported，实际 %v", err)
		}
	})
	t.Run("portal 没有 GlobalShortcuts", func(t *testing.T) {
		privateBus(t)
		startFake(t, false)
		_, err := Open(Options{})
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "GlobalShortcuts") {
			t.Fatalf("应为 ErrUnsupported 且说明缺接口，实际 %v", err)
		}
	})
}
