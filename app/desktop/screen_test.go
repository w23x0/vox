//go:build linux

package desktop

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/w23x0/Vox/app/internal/fakeportal"
	"github.com/w23x0/Vox/app/screen"
	"github.com/w23x0/Vox/contract"
)

// 假的字幕窗口：把收到的每一份记进 log，照 say 文件里的话回给 voxd。真的窗口在 screen/window。
const fakeScreen = `#!/usr/bin/env python3
import os, sys, threading, time
here = os.path.dirname(os.path.abspath(__file__))
mode = open(here + "/mode").read()
if mode == "unsupported":
    print("unsupported", flush=True); sys.exit()
page = sys.stdin.buffer.read(int(sys.stdin.buffer.readline()))
assert b"function show(" in page
log = open(here + "/log", "a", buffering=1)
log.write("open\n")
print("ready", flush=True)
def talk():
    while True:
        if os.path.exists(here + "/say"):
            line = open(here + "/say").read()
            os.remove(here + "/say")
            if line == "crash":
                print("显卡没了", file=sys.stderr, flush=True); os._exit(3)
            print(line, flush=True)
        time.sleep(.01)
threading.Thread(target=talk, daemon=True).start()
for line in sys.stdin:
    log.write(line)
log.write("closed\n")
`

type screenTest struct {
	*testing.T
	*Core
	dir string
}

func newScreenTest(t *testing.T, mode string) screenTest {
	t.Helper()
	c, _ := newCore(t)
	t.Cleanup(c.Close)
	c.recorder = &routeDevice{}
	useModels(t, c, liveModels(pluginModel))
	s := screenTest{t, c, t.TempDir()}
	c.screen.program = filepath.Join(s.dir, "vox-screen")
	mustPlugin(t, os.WriteFile(c.screen.program, []byte(fakeScreen), 0o700))
	s.write("mode", mode)
	return s
}

func (s screenTest) write(name, text string) {
	s.Helper()
	tmp := filepath.Join(s.dir, name+".tmp")
	mustPlugin(s.T, os.WriteFile(tmp, []byte(text), 0o600))
	mustPlugin(s.T, os.Rename(tmp, filepath.Join(s.dir, name)))
}

// until 等到窗口收到的内容符合 check，last 是最近一份。
func (s screenTest) until(what string, check func(log []string, last screen.View) bool) {
	s.Helper()
	var log []string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		raw, _ := os.ReadFile(filepath.Join(s.dir, "log"))
		log = strings.Split(strings.TrimSpace(string(raw)), "\n")
		var last screen.View
		for _, line := range log {
			var v screen.View
			if json.Unmarshal([]byte(line), &v) == nil {
				last = v
			}
		}
		if check(log, last) {
			return
		}
	}
	s.Fatalf("没有等到：%s\n%s", what, strings.Join(log, "\n"))
}

func ends(log []string, with string) bool { return log[len(log)-1] == with }

func texts(v screen.View) (out []string) {
	for _, st := range v.Streams {
		for _, raw := range st.Lines {
			var c contract.Caption
			_ = json.Unmarshal(raw, &c)
			out = append(out, c.Text)
		}
	}
	return out
}

func (s screenTest) call(method, params string) any {
	s.Helper()
	v, err := s.Core.Call(method, json.RawMessage(params))
	mustPlugin(s.T, err)
	return v
}

// program 装上并启用“任意程序”，让它听 game。
func (s screenTest) program() (id string, listen func() error) {
	s.Helper()
	dir := s.TempDir()
	raw, err := os.ReadFile("../plugins/program/plugin.json")
	mustPlugin(s.T, err)
	mustPlugin(s.T, os.WriteFile(filepath.Join(dir, "plugin.json"), raw, 0o600))
	if out, err := exec.CommandContext(s.Context(), "go", "build", "-o", filepath.Join(dir, "voxprogram"), "../plugins/program").CombinedOutput(); err != nil {
		s.Fatalf("%v %s", err, out)
	}
	h := s.plugins
	id = installExample(s.T, h, dir)
	on := true
	mustPlugin(s.T, h.configure(id, &on, map[string]string{"model": pluginModel}, false))
	return id, func() error {
		w := awaitWorkspace(s.T, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 })
		r := getPlugin(w, id).Requests[0]
		return s.setRoute(routeChoice{ID: id, Port: r.Port.ID, Revision: r.Revision, Source: "program:game"})
	}
}

// 选一个程序，它说的话翻成我的语言，出现在屏幕上。停了就关窗。
func TestProgramToScreen(t *testing.T) {
	noPortal(t)
	s := newScreenTest(t, "")
	s.Start()
	mustPlugin(t, s.plugins.setPersonalLanguage("zh"))
	id, listen := s.program()
	mustPlugin(t, listen())
	s.until("字幕送到屏幕", func(log []string, v screen.View) bool {
		return strings.Join(texts(v), "/") == "定稿/下一句" && !v.Grab && v.Place == screen.Bottom
	})
	// 界面回来看一眼，看得到同样的内容。
	d, err := s.plugins.routeData(id, "captions")
	mustPlugin(t, err)
	if d == nil || len(d.Samples) != 2 || d.Language != "zh" {
		t.Fatalf("%+v", d)
	}
	// 暂停只管发给别人的，自己看的字幕照常。
	mustPlugin(t, s.plugins.pause(true))
	if _, wanted := s.screenView(); !wanted {
		t.Fatal("暂停对外发送时收走了自己的字幕")
	}

	// 点得到时拖到上面，位置记住，重开也在。
	s.call("setScreenGrab", `{"on":true}`)
	s.until("点得到", func(_ []string, v screen.View) bool { return v.Grab })
	s.write("say", "place 0.25 0.1")
	moved := screen.Place{X: .25, Y: .1}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if v, _ := s.screenView(); v.Place == moved {
			break
		}
		if time.Now().After(end) {
			t.Fatal("没有记住位置")
		}
	}
	if st := s.call("setScreenGrab", `{"on":false}`).(State); st.Screen.Grab {
		t.Fatal("状态没有跟着变")
	}
	s.until("点得穿", func(_ []string, v screen.View) bool { return !v.Grab && v.Place == moved })
	again := testHost(t, s.plugins.root)
	if again.screen.Place == nil || *again.screen.Place != moved {
		t.Fatal("位置没有保存")
	}

	enabledPlugin(t, s.plugins, id, false)
	s.until("停用后关窗", func(log []string, _ screen.View) bool { return ends(log, "closed") })

	// 没有字幕时也能打开来调位置。
	s.call("setScreenGrab", `{"on":true}`)
	s.until("空着也能调", func(log []string, v screen.View) bool { return !ends(log, "closed") && v.Grab && len(v.Streams) == 0 })
	s.call("windowOpen", `{"open":false}`)
	s.until("调完关窗", func(log []string, _ screen.View) bool { return ends(log, "closed") })
}

// 显示不了就停下翻译，把原因告诉用户，再选一次来源可以重试。
func TestScreenFailure(t *testing.T) {
	noPortal(t)
	s := newScreenTest(t, "unsupported")
	s.Start()
	mustPlugin(t, s.plugins.setPersonalLanguage("zh"))
	id, listen := s.program()
	stopped := func(why string) {
		t.Helper()
		// 假的程序声音每次打开只给一帧，等上一次收走了再重试。
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			s.routes.mu.Lock()
			open := len(s.routes.sources)
			s.routes.mu.Unlock()
			if open == 0 && s.State().Screen.Problem != "" {
				break
			}
		}
		awaitWorkspace(t, s.plugins, func(w Workspace) bool {
			r := getPlugin(w, id).Requests
			return len(r) == 1 && r[0].Source == "" && r[0].Stream == 0 && strings.Contains(r[0].Problem, why) && len(s.tenant.Sessions()) == 0
		})
		if !strings.Contains(s.State().Screen.Problem, why) {
			t.Fatal(s.State().Screen)
		}
	}
	_ = listen()
	stopped("layer-shell")

	s.write("mode", "")
	mustPlugin(t, listen())
	s.until("换个环境后能用", func(_ []string, v screen.View) bool { return len(texts(v)) == 2 })
	if p := s.State().Screen.Problem; p != "" {
		t.Fatal("还留着旧的问题", p)
	}
	s.write("say", "crash")
	stopped("显卡没了")

	mustPlugin(t, os.Remove(s.screen.program))
	_ = listen()
	stopped("vox-screen")
}

// 全局热键切换点得到和点得穿，下次启动还在。
func TestScreenHotkey(t *testing.T) {
	addr := startBus(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_DATA_DIRS", filepath.Join(data, "none"))
	conn, err := dbus.Connect(addr)
	mustPlugin(t, err)
	defer conn.Close()
	fp, err := fakeportal.Serve(conn, 2)
	mustPlugin(t, err)
	h := newHarness(t)
	c := h.core
	c.screen.program = filepath.Join(t.TempDir(), "missing")
	fp.SetResponse(1)
	h.call("setScreenHotkey", map[string]bool{"on": true})
	hotkeyWait(t, h, func(s HotkeyState) bool { return s.Error != "" }, screenHotkey)
	saved := func(want bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			raw, _ := os.ReadFile(filepath.Join(h.dir, "config", "app-plugins.json"))
			if strings.Contains(string(raw), `"hotkey": true`) == want {
				return
			}
			if time.Now().After(end) {
				t.Fatal(string(raw))
			}
		}
	}
	saved(false) // 取消了就不再每次启动都弹
	fp.SetResponse(0)
	h.call("setScreenHotkey", map[string]bool{"on": true})
	hotkeyWait(t, h, func(s HotkeyState) bool { return s.Active }, screenHotkey)
	saved(true)
	mustPlugin(t, fp.Press(screenHotkey))
	mustPlugin(t, fp.Release(screenHotkey))
	// 这里没有窗口程序，切过去马上失败并退回点得穿，问题里说明原因。
	for end := time.Now().Add(5 * time.Second); c.State().Screen.Problem == ""; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("热键没有生效", c.State().Screen)
		}
	}
}
