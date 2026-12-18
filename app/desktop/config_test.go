package desktop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/w23x0/Vox/app/internal/fakeportal"
	"github.com/w23x0/Vox/app/plugin"
)

// 配置文件坏了：读得出错误、改不了、文件原样不动。密钥只进不出。
func TestConfigBrokenAndKeys(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	cfg := filepath.Join(h.dir, "config")

	b, _ := json.Marshal(h.core.State())
	if strings.Contains(string(b), "sk-test-123") {
		t.Fatal("State 里出现了密钥")
	}
	if fi, err := os.Stat(filepath.Join(cfg, "app-keys.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("密钥文件权限：%v %v", fi, err)
	}
	if _, err := h.core.Call("setKey", json.RawMessage(`{"id":"x","key":"sk-secret-999","extra":1}`)); err == nil || strings.Contains(err.Error(), "sk-secret") {
		t.Fatalf("参数不对的报错里不能带密钥：%v", err)
	}
	if err := h.callErr("setKey", map[string]string{"id": h.channel, "key": "sk a"}); err == nil {
		t.Fatal("带空白的密钥应当拒绝")
	}
	if err := h.callErr("saveChannel", map[string]any{"channel": map[string]any{"name": "x", "driver": "nope", "models": []any{}}}); err == nil {
		t.Fatal("不支持的协议应当报错")
	}
	if err := h.callErr("saveChannel", map[string]any{"channel": map[string]any{"name": "x", "driver": "openai", "endpoint": "ftp://x", "models": []any{}}}); err == nil {
		t.Fatal("地址不对应当报错")
	}
	if err := h.callErr("saveChannel", map[string]any{"channel": map[string]any{"id": h.channel, "name": "本机百炼", "driver": "openai", "models": []any{}}}); err == nil {
		t.Fatal("不能换协议")
	}
	h.call("saveChannel", map[string]any{"channel": map[string]any{"name": "兼容服务", "driver": "openai", "endpoint": "http://127.0.0.1:9/v1",
		"models": []map[string]string{{"id": "my-own", "api": "chat"}}}})
	var found bool
	for _, c := range h.core.State().Channels.List {
		if c.Name == "兼容服务" && c.Driver == "openai" && len(c.Models) == 1 && c.Models[0].API == "chat" {
			found = true
		}
	}
	if !found {
		t.Fatal("新渠道没存下来")
	}

	chPath := filepath.Join(cfg, "app-channels.json")
	os.WriteFile(chPath, []byte("{坏"), 0o600)
	st := h.core.State()
	if st.Channels.Error == "" || len(st.Models) != 0 {
		t.Fatalf("坏文件应当报出来：%+v", st.Channels)
	}
	if err := h.callErr("saveChannel", map[string]any{"channel": map[string]any{"name": "y", "driver": "openai", "models": []any{}}}); err == nil {
		t.Fatal("坏文件时不能保存")
	}
	if err := h.callErr("setKey", map[string]string{"id": h.channel, "key": "sk-new"}); err == nil {
		t.Fatal("坏文件时不能改密钥")
	}
	if b, _ := os.ReadFile(chPath); string(b) != "{坏" {
		t.Fatalf("坏文件被改了：%s", b)
	}

	os.WriteFile(chPath, []byte(`{"channels":[]}`), 0o600)
	os.Chmod(filepath.Join(cfg, "app-keys.json"), 0o644)
	if st := h.core.State(); !strings.Contains(st.Channels.Error, "chmod 600") {
		t.Fatalf("权限太宽：%+v", st.Channels)
	}
}

// startBus 起一条私有会话总线（不读系统服务目录，不会拉起任何真实服务），环境变量指向它。
func startBus(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("没有 dbus-daemon")
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "bus.conf")
	os.WriteFile(conf, []byte(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN" "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig><type>session</type><listen>unix:dir=`+dir+`</listen><auth>EXTERNAL</auth>
<policy context="default"><allow send_destination="*" eavesdrop="true"/><allow eavesdrop="true"/><allow own="*"/></policy></busconfig>`), 0o600)
	cmd := exec.Command("dbus-daemon", "--config-file="+conf, "--nofork", "--print-address=1")
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	buf := make([]byte, 512)
	n, _ := out.Read(buf)
	addr := strings.TrimSpace(string(buf[:n]))
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)
	return addr
}

func hotkeyWait(t *testing.T, h *harness, ok func(HotkeyState) bool, action string) HotkeyState {
	t.Helper()
	var st HotkeyState
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		st = h.core.hk.status(action)
		if ok(st) {
			return st
		}
	}
	t.Fatalf("热键状态不对：%+v", st)
	return st
}

type testHotkeyProc struct {
	r   *process
	out chan delivery
}

func newHotkeyProc(t *testing.T, h *harness, id, action string) testHotkeyProc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &process{ctx: ctx, cancel: cancel, out: make(chan delivery, 16), p: &installed{
		manifest: plugin.Manifest{Version: plugin.Version, ID: id, Name: "测试", Capabilities: []string{"hotkey"}},
		config:   pluginConfig{Capabilities: []string{"hotkey"}},
	}}
	r.p.run = r
	t.Cleanup(func() {
		cancel()
		h.core.plugins.mu.Lock()
		if r.p.run == r {
			r.p.run = nil
		}
		h.core.plugins.mu.Unlock()
		_ = h.core.plugins
	})
	if _, err := h.core.plugins.callCapability(r, "hotkey.subscribe", json.RawMessage(`{"action":"`+action+`","description":"测试动作"}`)); err != nil {
		t.Fatal(err)
	}
	return testHotkeyProc{r: r, out: r.out}
}

func nextHotkeyEvent(t *testing.T, p testHotkeyProc) plugin.Message {
	t.Helper()
	select {
	case d := <-p.out:
		return d.msg
	case <-time.After(3 * time.Second):
		t.Fatal("没有收到热键事件")
		return plugin.Message{}
	}
}

func TestHotkeyPortalActions(t *testing.T) {
	addr := startBus(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_DATA_DIRS", filepath.Join(data, "none"))
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fp, err := fakeportal.Serve(conn, 2)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	st := hotkeyWait(t, h, func(s HotkeyState) bool { return !s.Checking }, "")
	if !st.Supported || !st.CanConfigure || fp.AppID() != AppID {
		t.Fatalf("探测：%+v app=%q", st, fp.AppID())
	}
	one := newHotkeyProc(t, h, "test.one", "talk")
	two := newHotkeyProc(t, h, "test.two", "talk")

	// 用户取消：不算启用，返回原因。
	fp.SetResponse(1)
	if _, err := h.core.plugins.callCapability(one.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":true}`)); err == nil || !strings.Contains(err.Error(), "取消") {
		t.Fatalf("取消：%v", err)
	}
	st = hotkeyWait(t, h, func(s HotkeyState) bool { return s.Error != "" }, "test.one/talk")
	if st.Active {
		t.Fatalf("取消后不该启用：%+v", st)
	}

	// 同意：绑定一个动作，按键经宿主转给订阅者。
	fp.SetResponse(0)
	got, err := h.core.plugins.callCapability(one.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if st := got.(HotkeyState); !st.Active || st.Trigger != "Ctrl+Space" || st.Error != "" {
		t.Fatalf("启用后：%+v", st)
	}
	if err := fp.Press("test.one/talk"); err != nil {
		t.Fatal(err)
	}
	if msg := nextHotkeyEvent(t, one); msg.Op != "hotkey" || msg.ID != "talk" || !msg.Pressed {
		t.Fatalf("按下事件不对：%+v", msg)
	}
	if err := fp.Release("test.one/talk"); err != nil {
		t.Fatal(err)
	}
	if msg := nextHotkeyEvent(t, one); msg.Op != "hotkey" || msg.ID != "talk" || msg.Pressed {
		t.Fatalf("松开事件不对：%+v", msg)
	}
	if _, err := h.core.plugins.callCapability(one.r, "hotkey.configure", json.RawMessage(`{"action":"talk"}`)); err != nil {
		t.Fatal(err)
	}

	// 第二个插件的动作也能独立订阅和启用，事件不串。
	if _, err := h.core.plugins.callCapability(two.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"test.one/talk", "test.two/talk"} {
		if err := fp.Press(id); err != nil {
			t.Fatalf("绑定两个动作后缺少 %s：%v", id, err)
		}
	}
	if msg := nextHotkeyEvent(t, one); msg.ID != "talk" || !msg.Pressed {
		t.Fatalf("第一个插件事件：%+v", msg)
	}
	if msg := nextHotkeyEvent(t, two); msg.ID != "talk" || !msg.Pressed {
		t.Fatalf("第二个插件事件：%+v", msg)
	}
	fp.Release("test.one/talk")
	fp.Release("test.two/talk")
	nextHotkeyEvent(t, one)
	nextHotkeyEvent(t, two)

	// 停用第一个：第二个仍有效；按下已停用的动作不产生事件。
	if _, err := h.core.plugins.callCapability(one.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":false}`)); err != nil {
		t.Fatal(err)
	}
	if st := h.core.hk.status("test.two/talk"); !st.Active {
		t.Fatalf("停用一个不应影响另一个：%+v", st)
	}
}

func TestHotkeyUnsupported(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	hotkeyWait(t, h, func(s HotkeyState) bool { return !s.Checking }, "")
	p := newHotkeyProc(t, h, "test.plugin", "talk")
	if st := h.core.hk.status("test.plugin/talk"); st.Supported || st.Reason == "" {
		t.Fatalf("没有 portal：%+v", st)
	}
	if _, err := h.core.plugins.callCapability(p.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":true}`)); err == nil {
		t.Fatal("没有 portal 时启用应当报错")
	}
}

func TestHotkeyVersion1(t *testing.T) {
	addr := startBus(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_DATA_DIRS", filepath.Join(t.TempDir(), "none"))
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fakeportal.Serve(conn, 1); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	st := hotkeyWait(t, h, func(s HotkeyState) bool { return !s.Checking }, "")
	if !st.Supported || st.CanConfigure {
		t.Fatalf("版本 1：%+v", st)
	}
	p := newHotkeyProc(t, h, "test.plugin", "talk")
	if _, err := h.core.plugins.callCapability(p.r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.core.plugins.callCapability(p.r, "hotkey.configure", json.RawMessage(`{"action":"talk"}`)); err == nil || !strings.Contains(err.Error(), "系统设置") {
		t.Fatalf("版本 1 改键：%v", err)
	}
}

// .desktop 文件：没有时写一个带标记的；用户自己的同名文件不碰。
func TestEnsureDesktopEntry(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_DATA_DIRS", filepath.Join(data, "none"))
	c := &Core{opts: Options{Exec: []string{"/opt/my vox/vox-host"}}}
	path := filepath.Join(data, "applications", AppID+".desktop")
	if wrote, err := c.ensureDesktopEntry(); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `Exec="/opt/my vox/vox-host"`) || !strings.Contains(string(b), generatedMark) {
		t.Fatalf("%s", b)
	}
	if wrote, _ := c.ensureDesktopEntry(); wrote {
		t.Fatal("已是最新时不该再写")
	}
	os.WriteFile(path, []byte("[Desktop Entry]\nExec=mine\n"), 0o644)
	if wrote, _ := c.ensureDesktopEntry(); wrote {
		t.Fatal("用户自己的文件不该改")
	}
}

// 工具选择：Wayland 不用 xdotool；X11 先 xdotool。
func TestOutputTools(t *testing.T) {
	f := &fakeTools{missing: map[string]bool{"ydotool": true}}
	o := f.output(true)
	if tl := o.Tools(); len(tl.Paste) != 1 || tl.Paste[0] != "wtype" || tl.Session != "wayland" || tl.Hint != "" {
		t.Fatalf("%+v", tl)
	}
	d, err := o.Deliver(context.Background(), "字", OutputPaste)
	if err != nil || d.Summary != "已粘贴（wtype）" || strings.Join(f.take(), ",") != "wl-copy:字,wtype" {
		t.Fatalf("%+v %v", d, err)
	}
	x := f.output(false)
	if tl := x.Tools(); tl.Paste[0] != "xdotool" || tl.Clipboard[0] != "xclip" {
		t.Fatalf("%+v", tl)
	}
	f.set(func(f *fakeTools) { f.missing = map[string]bool{"ydotool": true, "wtype": true} })
	if tl := o.Tools(); !strings.Contains(tl.Hint, "ydotool") {
		t.Fatalf("缺粘贴工具的提示：%+v", tl)
	}
}
