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
)

func TestCleanText(t *testing.T) {
	for _, c := range []struct {
		in         string
		strip, brk bool
		want       string
	}{
		{"你好，世界。", false, false, "你好，世界。"},
		{"你好，世界。", true, false, "你好 世界"},
		{"「你好」、世界！", true, false, "你好 世界"},
		{"你好“世界”…继续——好", true, false, "你好 世界 继续 好"},
		{"你好。世界！", true, true, "你好\n世界"},
		{"真的？！", true, true, "真的"},
		{"Hello. World", true, true, "Hello\nWorld"},
		{"it is 3.5 percent, 1,000 people", true, true, "it is 3.5 percent 1,000 people"},
		{"don't stop 'quoted'", true, false, "don't stop quoted"},
		{"3+4=7 工资$5", true, false, "3+4=7 工资$5"},
		{" a  \n b ", true, false, "a\nb"},
	} {
		if got := CleanText(c.in, c.strip, c.brk); got != c.want {
			t.Errorf("CleanText(%q, %v, %v) = %q，想要 %q", c.in, c.strip, c.brk, got, c.want)
		}
		if got := CleanText(CleanText(c.in, c.strip, c.brk), c.strip, c.brk); got != c.want {
			t.Errorf("%q 处理两遍结果变了：%q", c.in, got)
		}
	}
}

// 历史里读不懂的行：不显示，但删别的条目时原样留着。
func TestHistoryKeepsBrokenLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.jsonl")
	h := NewHistory(path)
	a, _ := h.Append(HistoryEntry{Text: "一"})
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{坏掉的行\n")
	f.Close()
	h.Append(HistoryEntry{Text: "二"})
	p := h.List("", 0)
	if p.All != 2 || p.Broken != 1 || p.Entries[0].Text != "二" {
		t.Fatalf("%+v", p)
	}
	if err := h.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "{坏掉的行") || strings.Contains(string(b), `"一"`) {
		t.Fatalf("删除后：%s", b)
	}
	if p := h.List("", 1); p.Total != 1 || len(p.Entries) != 1 {
		t.Fatalf("%+v", p)
	}
}

// 配置文件坏了：读得出错误、改不了、文件原样不动。密钥只进不出。
func TestConfigBrokenAndKeys(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	cfg := filepath.Join(h.dir, "config")

	// State 和各种错误里都不出现密钥原文。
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
	if err := h.callErr("updateSettings", map[string]any{"output": "speaker"}); err == nil {
		t.Fatal("不认识的输出方式应当报错")
	}
	if err := h.callErr("updateSettings", map[string]any{"bogus": true}); err == nil {
		t.Fatal("不认识的参数应当报错，不能悄悄忽略")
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
	// 改名、加手填模型、指定接口类型：保存后立即可用。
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

	// 弄坏渠道文件：报出来、不能改、文件不动。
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
	if err := h.core.StartRecording(SourceHotkey); err == nil {
		t.Fatal("渠道读不出来时不能开始语音输入")
	}

	// 弄坏设置文件：同样。
	setPath := filepath.Join(cfg, settingsFile)
	for _, bad := range []string{`{"output":"loud"}`, "null"} {
		if err := os.WriteFile(setPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if st := h.core.State(); st.SettingsError == "" {
			t.Fatal("坏的设置文件应当报出来")
		}
		if err := h.callErr("updateSettings", map[string]any{"output": "clipboard"}); err == nil {
			t.Fatal("坏设置文件时不能改")
		}
		if b, _ := os.ReadFile(setPath); string(b) != bad {
			t.Fatalf("坏设置文件被改了：%s", b)
		}
	}

	// 密钥文件权限太宽：报出来，不读出密钥。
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

// 全局热键：经（假的）portal 绑定、按住说话、松开识别；取消、拒绝如实报告；停用后按键不再起作用；设置记住启用。
func TestHotkeyPortal(t *testing.T) {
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
	waitHotkey(t, h, func(s HotkeyState) bool { return !s.Checking })
	if s := h.core.Hotkey(); !s.Supported || s.Active || !s.CanConfigure {
		t.Fatalf("探测：%+v", s)
	}
	if fp.AppID() != AppID {
		t.Fatalf("app id：%q", fp.AppID())
	}

	// 用户在对话框里取消：不算启用。
	fp.SetResponse(1)
	if err := h.callErr("setHotkey", map[string]bool{"enabled": true}); err == nil || !strings.Contains(err.Error(), "取消") {
		t.Fatalf("取消：%v", err)
	}
	if s := h.core.Hotkey(); s.Active || s.Error == "" {
		t.Fatalf("取消后：%+v", s)
	}
	if st, _ := h.core.settings.get(); st.Hotkey {
		t.Fatal("取消后设置里不该是启用")
	}
	// 同意：绑定上，记进设置。
	fp.SetResponse(0)
	h.call("setHotkey", map[string]bool{"enabled": true})
	if s := h.core.Hotkey(); !s.Active || s.Trigger != "Ctrl+Space" || s.Error != "" {
		t.Fatalf("启用后：%+v", s)
	}
	if st, _ := h.core.settings.get(); !st.Hotkey {
		t.Fatal("启用后设置里应当记下")
	}
	h.call("configureHotkey", nil)

	// 按住说话，松开识别。
	before := h.core.Dictation().Last
	fp.Press("dictate")
	waitState(t, h, func(s DictationStatus) bool { return s.State == "recording" && s.Source == SourceHotkey })
	time.Sleep(400 * time.Millisecond)
	fp.Release("dictate")
	if r := h.waitResult(before); r.Text != "你好 世界" || !r.OK {
		t.Fatalf("热键说话：%+v", r)
	}
	// 桌面按住时重复发「按下」（见过松开之后）：当连发，只录一段，松开才结束。
	before = h.core.Dictation().Last
	fp.Press("dictate")
	waitState(t, h, func(s DictationStatus) bool { return s.State == "recording" })
	for range 3 {
		time.Sleep(100 * time.Millisecond)
		fp.Press("dictate")
	}
	time.Sleep(100 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("连发的按下不该结束录音：%+v", s)
	}
	fp.Release("dictate")
	if r := h.waitResult(before); !r.OK || r.Text == "" {
		t.Fatalf("连发后松开：%+v", r)
	}

	// 按一下开始、再按一下结束：松开不结束。
	h.call("updateSettings", map[string]string{"hotkeyMode": "toggle"})
	before = h.core.Dictation().Last
	calls := h.up.count()
	fp.Press("dictate")
	waitState(t, h, func(s DictationStatus) bool {
		return s.State == "recording" && strings.Contains(s.Tooltip, "再按一次")
	})
	fp.Release("dictate")
	time.Sleep(400 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("toggle 下松开不该结束：%+v", s)
	}
	fp.Press("dictate")
	fp.Release("dictate")
	if r := h.waitResult(before); !r.OK || r.Text != "你好 世界" || h.up.count() != calls+1 {
		t.Fatalf("toggle 说话：%+v", r)
	}
	h.call("updateSettings", map[string]string{"hotkeyMode": "hold"})

	// 窗口按钮开始的录音，松开热键不影响它。
	h.core.StartRecording(SourceWindow)
	fp.Release("dictate")
	time.Sleep(100 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("松开热键不该结束窗口开始的录音：%+v", s)
	}
	h.core.CancelDictation()

	// 停用：按键不再起作用。
	h.call("setHotkey", map[string]bool{"enabled": false})
	if s := h.core.Hotkey(); s.Active {
		t.Fatalf("停用后：%+v", s)
	}
	fp.Press("dictate") // 会话已关，假 portal 仍按旧会话发信号：Vox 要认得不是自己的
	time.Sleep(200 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "idle" {
		t.Fatalf("停用后按键不该开始录音：%+v", s)
	}
	if st, _ := h.core.settings.get(); st.Hotkey {
		t.Fatal("停用后设置里应当关掉")
	}
}

func waitHotkey(t *testing.T, h *harness, ok func(HotkeyState) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok(h.core.Hotkey()) {
			return
		}
	}
	t.Fatalf("热键状态不对：%+v", h.core.Hotkey())
}

// 启动时上次启用过的热键自动重新绑定；没有 portal 时如实说不支持。
func TestHotkeyRestoreAndUnsupported(t *testing.T) {
	addr := startBus(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	noPortalBus := func() {
		h := newHarness(t)
		waitHotkey(t, h, func(s HotkeyState) bool { return !s.Checking })
		if s := h.core.Hotkey(); s.Supported || s.Reason == "" {
			t.Fatalf("没有 portal：%+v", s)
		}
		if err := h.callErr("setHotkey", map[string]bool{"enabled": true}); err == nil {
			t.Fatal("没有 portal 时启用应当报错")
		}
	}
	noPortalBus()

	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fp, err := fakeportal.Serve(conn, 1)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	waitHotkey(t, h, func(s HotkeyState) bool { return !s.Checking })
	h.core.settings.update(func(s *Settings) error { s.Hotkey = true; return nil })
	h.core.Close()
	// 同一配置目录再起一个（相当于重启 Vox）。
	c, err := New(Options{Shell: "test", Exec: []string{"/x/vox"}, ConfigDir: filepath.Join(h.dir, "config"),
		AutostartDir: filepath.Join(h.dir, "autostart"), HistoryPath: filepath.Join(h.dir, "h.jsonl"),
		Recorder: h.rec, Output: h.tools.output(true), Notify: func(string, string) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Start()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && !c.Hotkey().Active; time.Sleep(10 * time.Millisecond) {
	}
	if s := c.Hotkey(); !s.Active || s.CanConfigure || fp.Binds() == 0 {
		t.Fatalf("重启后应当自动重新绑定（版本 1 不能在程序里改键）：%+v", s)
	}
	if err := c.ConfigureHotkey(); err == nil || !strings.Contains(err.Error(), "系统设置") {
		t.Fatalf("版本 1 改键：%v", err)
	}
}

// .desktop 文件：没有时写一个带标记的；用户自己的同名文件不碰。
func TestEnsureDesktopEntry(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_DATA_DIRS", filepath.Join(data, "none"))
	c := &Core{opts: Options{Exec: []string{"/opt/my vox/vox-wails"}}}
	path := filepath.Join(data, "applications", AppID+".desktop")
	if wrote, err := c.ensureDesktopEntry(); err != nil || !wrote {
		t.Fatal(wrote, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `Exec="/opt/my vox/vox-wails"`) || !strings.Contains(string(b), generatedMark) {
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
