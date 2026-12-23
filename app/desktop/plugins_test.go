//go:build linux

package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
)

func mustPlugin(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testHost(t *testing.T, root string) *pluginHost {
	t.Helper()
	h := newPluginHost(t.Context(), root, func(string, any) {})
	h.start()
	t.Cleanup(h.close)
	return h
}
func installExample(t *testing.T, h *pluginHost, dir string) string {
	t.Helper()
	if !filepath.IsAbs(dir) {
		dir = filepath.Join("..", "plugins", dir)
	}
	path, err := filepath.Abs(dir)
	mustPlugin(t, err)
	id, err := h.install(path)
	mustPlugin(t, err)
	return id
}
func enabledPlugin(t *testing.T, h *pluginHost, id string, v bool) {
	t.Helper()
	mustPlugin(t, h.configure(id, &v, nil, false))
}
func awaitWorkspace(t *testing.T, h *pluginHost, check func(Workspace) bool) Workspace {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; {
		w := h.snapshot()
		if check(w) {
			return w
		}
		if time.Now().After(end) {
			data, _ := json.Marshal(w)
			t.Fatalf("宿主状态未到达预期 %s", data)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func getPlugin(w Workspace, id string) PluginState {
	for _, s := range w.Plugins {
		if s.Manifest.ID == id {
			return s
		}
	}
	return PluginState{}
}

// bindStream 直接把一路现成内容接给插件，stream 为 0 时撤销。
func bindStream(h *pluginHost, id, port string, revision, stream uint64) error {
	ref := requestRef{id, port, revision}
	if stream == 0 {
		return h.revoke(ref)
	}
	h.mu.Lock()
	s := h.streams[stream]
	h.mu.Unlock()
	if s == nil {
		return errors.New("没有这一路内容")
	}
	return h.bind(ref, s, nil, "")
}

// routePlugin 像窗口那样给插件唯一的一项需求选来源。
func routePlugin(t *testing.T, c *Core, id, source string) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, c.plugins, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 })
	r := getPlugin(w, id).Requests[0]
	mustPlugin(t, c.setRoute(routeChoice{ID: id, Port: r.Port.ID, Revision: r.Revision, Source: source}))
	return getPlugin(c.plugins.snapshot(), id).Requests[0]
}

func bindPlugin(t *testing.T, h *pluginHost, id string, stream uint64) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) > 0 })
	r := getPlugin(w, id).Requests[0]
	mustPlugin(t, bindStream(h, id, r.Port.ID, r.Revision, stream))
	return getPlugin(h.snapshot(), id).Requests[0]
}
func testView(t *testing.T, h *pluginHost, id string) ViewRef {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Views) != 0 })
	return getPlugin(w, id).Views[0].ViewRef
}
func pluginEvent(t *testing.T, h *pluginHost, id string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	mustPlugin(t, err)
	mustPlugin(t, h.viewEvent(testView(t, h, id), data))
}
func readBook(h *pluginHost, w Workspace, id string) []contract.Caption {
	info := getPlugin(w, id)
	if len(info.Views) == 0 {
		return nil
	}
	d, _ := h.viewData(info.Views[0].ViewRef)
	var book struct{ Items []contract.Caption }
	_ = json.Unmarshal(d.Value, &book)
	return book.Items
}

type displayTest struct {
	h      *pluginHost
	ref    ViewRef
	stream uint64
}

func selectDisplay(t *testing.T, h *pluginHost, stream uint64) displayTest {
	t.Helper()
	id := installReader(t, h)
	enabledPlugin(t, h, id, true)
	ref := testView(t, h, id)
	mustPlugin(t, h.viewSource(ref, stream, true))
	return displayTest{h, ref, stream}
}
func (d displayTest) lines() []contract.Caption {
	v, _ := d.h.viewData(d.ref)
	var out []contract.Caption
	for _, s := range v.Streams {
		if s.ID != d.stream {
			continue
		}
		for _, sample := range s.Samples {
			var c contract.Caption
			if json.Unmarshal(sample.Value, &c) == nil {
				out = append(out, c)
			}
		}
	}
	return out
}
func (d displayTest) has(want string) bool {
	lines := d.lines()
	return len(lines) > 0 && lines[len(lines)-1].Text == want
}

func TestInstalledPluginLifecycle(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	id := installExample(t, h, "notebook")
	if getPlugin(h.snapshot(), id).Running {
		t.Fatal("安装后不应运行")
	}
	enabledPlugin(t, h, id, true)
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 && len(w.Streams) == 1 })
	s := w.Streams[0].ID
	display := selectDisplay(t, h, s)
	req := bindPlugin(t, h, id, s)
	pluginEvent(t, h, id, map[string]string{"write": "第一句"})
	awaitWorkspace(t, h, func(w Workspace) bool {
		items := readBook(h, w, id)
		return display.has("第一句") && len(items) == 1 && items[0].Speaker == "我"
	})
	pluginEvent(t, h, id, map[string]bool{"new": true})
	awaitWorkspace(t, h, func(w Workspace) bool {
		return len(w.Streams) == 1 && w.Streams[0].ID != s && len(display.lines()) == 0 && getPlugin(w, id).Requests[0].Stream == 0
	})
	if bindStream(h, id, req.Port.ID, req.Revision, s) == nil {
		t.Fatal("复用了上一场的授权")
	}
	mustPlugin(t, h.pause(true))
	h.close()
	h2 := testHost(t, root)
	awaitWorkspace(t, h2, func(w Workspace) bool {
		book := getPlugin(w, id)
		reader := getPlugin(w, display.ref.ID)
		return w.Paused && len(book.Requests) == 1 && book.Requests[0].Stream == 0 &&
			len(reader.Views) == 1 && len(reader.Views[0].Streams) == 0
	})
	mustPlugin(t, h2.configure(id, nil, nil, true))
	if len(h2.snapshot().Streams) != 0 {
		t.Fatal("插件移除后仍有流")
	}
}

// 插件报错退出时，用户要能看到它自己说的原因，改好设置就能再启动。
func TestPluginExitReason(t *testing.T) {
	h := testHost(t, t.TempDir())
	id := installExample(t, h, "osc")
	settings := map[string]string{"language": "en", "model": pluginModel, "port": "abc"}
	on := true
	mustPlugin(t, h.configure(id, &on, settings, false))
	w := awaitWorkspace(t, h, func(w Workspace) bool { return !getPlugin(w, id).Running })
	if p := getPlugin(w, id).Problem; !strings.Contains(p, "abc") || strings.Contains(p, "Traceback") {
		t.Fatalf("没有说明插件为什么退出：%q", p)
	}
	settings["port"] = "9000"
	mustPlugin(t, h.configure(id, nil, settings, false))
	w = awaitWorkspace(t, h, func(w Workspace) bool { return getPlugin(w, id).Ready })
	if getPlugin(w, id).Problem != "" {
		t.Fatal("改好以后还留着旧的问题")
	}
}

// 必填的设置没填时不启动，也不留下半启用的状态。
func TestRequiredSettings(t *testing.T) {
	h := testHost(t, t.TempDir())
	pkg := t.TempDir()
	raw := `{"version":1,"id":"test.required","name":"要填地址","views":[{"id":"v","name":"页","accepts":["text"]}],
		"settings":[{"id":"url","label":"地址","required":true},{"id":"note","label":"备注"}]}`
	mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), []byte(raw), 0600))
	id := installExample(t, h, pkg)
	on := true
	if err := h.configure(id, &on, nil, false); err == nil || !strings.Contains(err.Error(), "地址") {
		t.Fatal("没有说明缺哪一项", err)
	}
	if p := getPlugin(h.snapshot(), id); p.Enabled || p.Running {
		t.Fatal("没填完就启用了")
	}
	mustPlugin(t, h.configure(id, &on, map[string]string{"url": "a", "note": ""}, false))
	if h.configure(id, nil, map[string]string{"url": " ", "note": ""}, false) == nil {
		t.Fatal("使用中清掉了必填项")
	}
	if p := getPlugin(h.snapshot(), id); !p.Running || p.Settings["url"] != "a" {
		t.Fatal("拒绝以后没有保留原来的设置")
	}
}

func TestPluginPackageAndPermissions(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	pkg := t.TempDir()
	m := plugin.Manifest{Version: 1, ID: "x", Name: "Test", Entry: "../escape"}
	write := func() {
		b, _ := json.Marshal(m)
		mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), b, 0600))
	}
	write()
	if _, err := h.install(pkg); err == nil {
		t.Fatal("目录穿越")
	}
	m.Entry = "program"
	write()
	mustPlugin(t, os.Symlink("/bin/false", filepath.Join(pkg, "program")))
	if _, err := h.install(pkg); err == nil {
		t.Fatal("跟随了外部符号链接")
	}
	mustPlugin(t, os.WriteFile(h.config(), []byte("{broken"), 0600))
	h2 := testHost(t, root)
	if !h2.snapshot().Paused || h2.pause(false) == nil {
		t.Fatal("损坏配置仍可启用外发")
	}
	b, _ := os.ReadFile(h.config())
	if string(b) != "{broken" {
		t.Fatal("覆盖了损坏的配置")
	}
}

func linkPackage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"plugin.json", "link.html", "link.css", "link.js"} {
		b, err := os.ReadFile("../plugins/link/" + name)
		mustPlugin(t, err)
		mustPlugin(t, os.WriteFile(filepath.Join(dir, name), b, 0600))
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "voxlink"), "../plugins/link")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(data))
	}
	return dir
}

// pluginModel 是自带插件支持的第一个翻译模型，测试里换成假的。
const pluginModel = "qwen3.8-livetranslate-flash-realtime"

func TestRevokedPluginDoesNotDrainQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newPluginHost(ctx, t.TempDir(), func(string, any) {})
	p := &installed{}
	r := &process{p: p, ctx: ctx, cancel: cancel, out: make(chan delivery, 4), requests: map[string]*subscription{}}
	p.run = r
	h.plugins["private"] = p
	s := &subscription{port: plugin.Port{ID: "dest", Scope: plugin.Private}, stream: 1}
	r.requests["dest"] = s
	h.deliver(r, s, &liveStream{StreamInfo: StreamInfo{ID: 1}}, json.RawMessage(`"不能补发"`))
	mustPlugin(t, h.pause(true))
	mustPlugin(t, h.pause(false))
	reader, writer, err := os.Pipe()
	mustPlugin(t, err)
	defer reader.Close()
	done := make(chan struct{})
	go func() { h.write(r, writer); close(done) }()
	dec := json.NewDecoder(reader)
	for range 2 {
		var msg plugin.Message
		mustPlugin(t, dec.Decode(&msg))
		if msg.Op != "pause" {
			t.Fatal("恢复时发送了排队的旧内容")
		}
	}
	cancel()
	<-done
}

// 由测试显式提交每个帧，便于区分暂停前后产生的内容。
type collaborationRecorder struct {
	Recorder
	put func([]byte)
	on  atomic.Bool
}

func (r *collaborationRecorder) Record(device string, rate int, put func([]byte)) (func() error, error) {
	r.put = put
	r.on.Store(true)
	return func() error { r.on.Store(false); return nil }, nil
}
func (*collaborationRecorder) Close() {}
