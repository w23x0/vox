package desktop

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newCore(t *testing.T) (*Core, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := New(Options{Shell: "host", Exec: []string{"/opt/my vox/vox-host"}, ConfigDir: filepath.Join(dir, "config"), AutostartDir: filepath.Join(dir, "autostart")})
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
	if !s.Autostart.Enabled || s.Autostart.Shell != "host" || s.Autostart.Exec != `"/opt/my vox/vox-host" --background` {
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
	got := execLine([]string{"/usr/bin/host", "/a b/app", `x"$y`, "50%", ""})
	want := `/usr/bin/host "/a b/app" "x\\"\\$y" 50%% ""`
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

func TestCoreWithoutShell(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("XDG_DATA_DIRS", dir)
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Call("workspace", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetAutostart(true); err == nil {
		t.Fatal("未提供启动命令时写入了自启项")
	}
	if wrote, err := c.ensureDesktopEntry(); wrote || err == nil {
		t.Fatal("未提供启动命令时生成了注册文件")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Fatalf("不应写入宿主配置 %v %v", entries, err)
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
	go first.Serve(func(method string, params json.RawMessage) (any, error) {
		if method != "echo" {
			return nil, errors.New("不支持 " + method)
		}
		return params, nil
	})
	var got map[string]string
	if err := Request(dir, "echo", map[string]string{"text": "你好"}, &got); err != nil || got["text"] != "你好" {
		t.Fatal("常驻的实例没有回应", got, err)
	}
	if err := Request(dir, "other", nil, nil); err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatal("错误没有传回", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Request(dir, "echo", nil, nil); !errors.Is(err, ErrNotRunning) {
		t.Fatal("退出后应报没有在运行", err)
	}
	again, err := Claim(dir)
	if err != nil {
		t.Fatal("放开后应当能再拿到锁：", err)
	}
	again.Close()
}

// 窗口连上后先收到 ready，再收到最新状态。读得慢只会漏掉中间状态，断开后常驻进程知道窗口关了。
func TestInstanceEvents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	in, err := Claim(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	open := make(chan bool, 4)
	in.Watching = func(on bool) { open <- on }
	in.Emit("workspace", "没有窗口时丢弃")
	go in.Serve(func(string, json.RawMessage) (any, error) { return nil, nil })
	conn, err := net.Dial("unix", filepath.Join(dir, "desktop.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(map[string]string{"method": "events"}); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(conn)
	next := func() (e instanceEvent) {
		t.Helper()
		if err := dec.Decode(&e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	if e := next(); e.Event != "ready" {
		t.Fatal("连上后应先收到 ready", e)
	}
	if !<-open {
		t.Fatal("没有报告窗口打开")
	}
	for i := range 2000 {
		in.Emit("workspace", i)
	}
	seen, last := 0, "1999"
	for {
		e := next()
		seen++
		if string(e.Data) == last {
			break
		}
	}
	if seen > 2000 {
		t.Fatal("重复推送了旧状态", seen)
	}
	conn.Close()
	select {
	case on := <-open:
		if on {
			t.Fatal("断开却报告打开")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有报告窗口关闭")
	}
}

func TestClaimRejectsSharedDir(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0o777)
	if _, err := Claim(dir); err == nil {
		t.Fatal("别人可写的运行目录应当拒绝")
	}
}
