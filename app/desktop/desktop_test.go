package desktop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newCore(t *testing.T) (*Core, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := New(Options{Shell: "wails", Exec: []string{"/opt/my vox/vox-wails"}, ConfigDir: filepath.Join(dir, "config"), AutostartDir: filepath.Join(dir, "autostart")})
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

func TestAutostartRoundTrip(t *testing.T) {
	c, dir := newCore(t)
	if c.State().Autostart.Enabled {
		t.Fatal("一开始不该是开的")
	}
	s, err := c.SetAutostart(true)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Autostart.Enabled || s.Autostart.Shell != "wails" || s.Autostart.Exec != `"/opt/my vox/vox-wails" --background` {
		t.Fatalf("开了之后状态不对：%+v", s.Autostart)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "autostart", "vox.desktop"))
	if !strings.Contains(string(b), "[Desktop Entry]\nType=Application\n") {
		t.Fatalf("自启项内容：%s", b)
	}
	if s, err = c.SetAutostart(false); err != nil || s.Autostart.Enabled {
		t.Fatalf("关掉：%v %+v", err, s.Autostart)
	}
	if _, err := os.Stat(filepath.Join(dir, "autostart", "vox.desktop")); !os.IsNotExist(err) {
		t.Fatal("关掉后自启项还在")
	}
	if _, err = c.SetAutostart(false); err != nil {
		t.Fatal("重复关掉不该报错：", err)
	}
}

func TestAutostartDisabledByDesktop(t *testing.T) {
	dir := t.TempDir()
	a := Autostart{Dir: dir}
	os.WriteFile(filepath.Join(dir, "vox.desktop"), []byte("[Desktop Entry]\nExec=vox\nX-GNOME-Autostart-enabled=false\n"), 0o644)
	if a.State().Enabled {
		t.Fatal("X-GNOME-Autostart-enabled=false 应当算没开")
	}
	os.WriteFile(filepath.Join(dir, "vox.desktop"), []byte("[Desktop Entry]\nExec=vox\nHidden=true\n"), 0o644)
	if a.State().Enabled {
		t.Fatal("Hidden=true 应当算没开")
	}
}

func TestExecLine(t *testing.T) {
	got := execLine([]string{"/usr/bin/electron", "/a b/app", `x"$y`, "50%", ""})
	want := `/usr/bin/electron "/a b/app" "x\\"\\$y" 50%% ""`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestStateChannels(t *testing.T) {
	c, _ := newCore(t)
	s := c.State()
	if !s.Channels.Fresh || len(s.Channels.List) == 0 || s.Channels.Error != "" {
		t.Fatalf("没有配置文件时应列出内置默认渠道：%+v", s.Channels)
	}
	if _, err := os.Stat(s.Channels.Dir); !os.IsNotExist(err) {
		t.Fatal("读状态不应写配置目录")
	}
	if err := os.MkdirAll(s.Channels.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.Channels.Dir, "app-channels.json"), []byte("{坏"), 0o600)
	if s = c.State(); s.Channels.Error == "" {
		t.Fatal("坏的配置文件应当报出来")
	}
}

func TestCall(t *testing.T) {
	c, _ := newCore(t)
	if _, err := c.Call("setAutostart", json.RawMessage(`{}`)); err == nil {
		t.Fatal("缺参数应当报错")
	}
	if _, err := c.Call("nope", nil); err == nil {
		t.Fatal("不支持的方法应当报错")
	}
	r, err := c.Call("setAutostart", json.RawMessage(`{"enabled":true}`))
	if err != nil || !r.(State).Autostart.Enabled {
		t.Fatalf("%v %+v", err, r)
	}
	b, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(b), `"autostart":{"enabled":true`) {
		t.Fatalf("%v %s", err, b)
	}
}

func TestPolicy(t *testing.T) {
	if !ShowAtStart(false, true) || !ShowAtStart(true, false) || ShowAtStart(true, true) {
		t.Fatal("ShowAtStart")
	}
	if !QuitOnClose(false) || QuitOnClose(true) {
		t.Fatal("QuitOnClose")
	}
}

func TestClaim(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	first, err := Claim(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 同一进程里另开一个文件描述符也会被 flock 挡住，可以当第二个实例用。
	if _, err := Claim(dir); !errors.Is(err, ErrRunning) {
		t.Fatal("第二个实例应当得到 ErrRunning：", err)
	}
	select {
	case <-first.Activations():
	case <-time.After(2 * time.Second):
		t.Fatal("第一个实例没收到叫出窗口的请求")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Claim(dir)
	if err != nil {
		t.Fatal("放开后应当能再拿到锁：", err)
	}
	again.Close()
}

func TestClaimRejectsSharedDir(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o777)
	if _, err := Claim(dir); err == nil {
		t.Fatal("别人可写的运行目录应当拒绝")
	}
}
