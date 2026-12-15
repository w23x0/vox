//go:build linux

package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

func TestViewPackageAndRestart(t *testing.T) {
	h := testHost(t, t.TempDir())
	dir := t.TempDir()
	m := plugin.Manifest{ID: "test", Version: 1, Name: "独立页面", Views: []plugin.View{{ID: "main", Name: "页面", HTML: "body.html", Script: "app.js"}}}
	write := func(name, text string) {
		t.Helper()
		mustPlugin(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0600))
	}
	save := func() { b, err := json.Marshal(m); mustPlugin(t, err); write("plugin.json", string(b)) }
	write("body.html", "<main>my view</main>")
	write("ignored", "private")
	save()
	if _, err := h.install(dir); err == nil {
		t.Fatal("缺少脚本的包仍可安装")
	}
	mustPlugin(t, os.Symlink(filepath.Join(dir, "ignored"), filepath.Join(dir, "app.js")))
	if _, err := h.install(dir); err == nil {
		t.Fatal("复制了链接到其他文件的脚本")
	}
	mustPlugin(t, os.Remove(filepath.Join(dir, "app.js")))
	write("app.js", "window.vox.onUpdate(() => {})")
	m.Views[0].Script = "../app.js"
	save()
	if _, err := h.install(dir); err == nil {
		t.Fatal("接受目录外资源")
	}
	m.Views[0].Script = "app.js"
	save()
	id := installExample(t, h, dir)
	if _, err := os.Stat(filepath.Join(h.dir(id), "ignored")); !os.IsNotExist(err) {
		t.Fatal("复制了未声明文件")
	}
	enabledPlugin(t, h, id, true)
	r := testView(t, h, id)
	bundle, err := h.viewBundle(r)
	mustPlugin(t, err)
	if bundle.Interactive || !strings.Contains(bundle.HTML, "my view") || bundle.Script == "" {
		t.Fatal(bundle)
	}
	if h.viewEvent(r, json.RawMessage(`"command"`)) == nil {
		t.Fatal("纯渲染页面获得了命令管道")
	}
	if h.viewLayer(r, &LayerPlacement{Anchor: "top", Width: 500, Height: 120}) == nil {
		t.Fatal("未声明悬浮显示")
	}
	mustPlugin(t, h.viewWindow(r, true, 0))
	old := getPlugin(h.snapshot(), id).Views[0].Window
	mustPlugin(t, h.viewWindow(r, false, old))
	mustPlugin(t, h.viewWindow(r, true, 0))
	mustPlugin(t, h.viewWindow(r, false, old))
	if current := getPlugin(h.snapshot(), id).Views[0].Window; current == 0 || current == old {
		t.Fatal("旧窗口关掉了新窗口")
	}
	enabledPlugin(t, h, id, false)
	enabledPlugin(t, h, id, true)
	if _, err := h.viewBundle(r); err == nil {
		t.Fatal("仍在给旧实例提供资源")
	}
	if _, err := h.viewData(r); err == nil {
		t.Fatal("仍在给旧实例提供数据")
	}
	if h.viewWindow(r, true, 0) == nil || getPlugin(h.snapshot(), id).Views[0].Window != 0 {
		t.Fatal("旧实例能控制新实例")
	}
}

func TestViewSourcesAndRevocation(t *testing.T) {
	h := testHost(t, t.TempDir())
	h.mu.Lock()
	a := h.openStream(StreamInfo{Kind: "captions", Session: "a", Source: "one"}, routing.Source{Session: "a", Origin: "one", Speaker: "甲"})
	b := h.openStream(StreamInfo{Kind: "captions", Session: "b", Source: "two", Received: true}, routing.Source{Session: "b", Origin: "two", Speaker: "乙"})
	c := h.openStream(StreamInfo{Kind: "voice", Rate: 16000}, routing.Source{})
	h.mu.Unlock()
	emit := func(s *liveStream, text string, final bool) {
		b, _ := json.Marshal(contract.Caption{ID: "same", Role: contract.CaptionTarget, Text: text, Final: final})
		f, err := plugin.Frame("captions", b)
		mustPlugin(t, err)
		h.mu.Lock()
		h.publish(s, f)
		h.mu.Unlock()
	}
	emit(a, "第一句预览", false)
	emit(b, "另一场", true)
	display := selectDisplay(t, h, a.ID)
	data := func() ViewData { t.Helper(); d, err := h.viewData(display.ref); mustPlugin(t, err); return d }
	if len(data().Streams) != 1 || !display.has("第一句预览") {
		t.Fatal("未经选择的会话被混入")
	}
	if h.viewSource(display.ref, c.ID, true) == nil {
		t.Fatal("页面取得未声明类型")
	}
	mustPlugin(t, h.viewSource(display.ref, b.ID, true))
	mustPlugin(t, h.pause(true))
	emit(a, "第一句定稿", true)
	emit(a, "迟到", false)
	d := data()
	if !display.has("第一句定稿") || len(d.Streams) != 2 || len(d.Streams[0].Samples) != 1 || len(d.Streams[1].Samples) != 1 ||
		d.Streams[0].Samples[0].Order >= d.Streams[1].Samples[0].Order || d.Streams[0].Speaker != "甲" || !d.Streams[1].Received ||
		!strings.Contains(string(d.Streams[1].Samples[0].Value), "另一场") {
		t.Fatal("多来源同编号内容冲突或顺序改变", d)
	}
	settings := d.Settings
	settings["size"] = "36"
	mustPlugin(t, h.configure(display.ref.ID, nil, settings, false))
	if d := data(); len(d.Streams) != 2 || d.Settings["size"] != "36" {
		t.Fatal("调整外观导致订阅丢失")
	}
	mustPlugin(t, h.viewSource(display.ref, a.ID, false))
	h.mu.Lock()
	h.closeStream(b)
	h.openStream(StreamInfo{Kind: "captions", Session: "b", Source: "two", Received: true}, routing.Source{Session: "b", Origin: "two"})
	h.mu.Unlock()
	if len(data().Streams) != 0 || h.viewSource(display.ref, b.ID, true) == nil {
		t.Fatal("关闭或撤回时没有清除授权")
	}
}

func TestViewEventBoundToOwner(t *testing.T) {
	h := testHost(t, t.TempDir())
	id := installExample(t, h, "notebook")
	enabledPlugin(t, h, id, true)
	ref := testView(t, h, id)
	wrong := ref
	wrong.View = "connection"
	if h.viewEvent(wrong, json.RawMessage(`"connect"`)) == nil {
		t.Fatal("转给了未声明的页面")
	}
	if h.viewEvent(ref, json.RawMessage(`"`+strings.Repeat("a", 65536)+`"`)) == nil {
		t.Fatal("未拦截超长指令")
	}
	msg := json.RawMessage(`{"write":"hello","op":"pauseSending","id":"other"}`)
	mustPlugin(t, h.viewEvent(ref, msg))
	awaitWorkspace(t, h, func(w Workspace) bool { return len(readBook(h, w, id)) == 1 })
	if h.snapshot().Paused {
		t.Fatal("页面伪造了宿主方法")
	}
	if b, _ := json.Marshal(h.snapshot()); strings.Contains(string(b), "hello") {
		t.Fatal("页面内容混入桌面广播")
	}
	enabledPlugin(t, h, id, false)
	enabledPlugin(t, h, id, true)
	_ = testView(t, h, id)
	if h.viewEvent(ref, msg) == nil {
		t.Fatal("旧页面仍能操作新进程")
	}
}

// 非文字内容以原编码送入用户选定的页面。未授予显示权时不保留这类帧。
func TestViewMedia(t *testing.T) {
	h := testHost(t, t.TempDir())
	dir := t.TempDir()
	m := plugin.Manifest{ID: "media", Version: 1, Name: "Media", Views: []plugin.View{
		{ID: "monitor", Name: "Monitor", HTML: "index.html", Accepts: []string{"voice", "image", "text"}},
		{ID: "other", Name: "Other", HTML: "index.html", Accepts: []string{"image"}},
	}}
	manifest, err := json.Marshal(m)
	mustPlugin(t, err)
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "plugin.json"), manifest, 0600))
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<main></main>"), 0600))
	id := installExample(t, h, dir)
	enabledPlugin(t, h, id, true)
	ref := testView(t, h, id)
	for _, item := range []struct {
		kind  string
		rate  int
		value string
	}{
		{"voice", 16000, `"AQI="`}, {"image", 0, `"iVBORw0KGgo="`}, {"text", 0, `"hello"`},
	} {
		f, e := plugin.Frame(item.kind, json.RawMessage(item.value))
		mustPlugin(t, e)
		h.mu.Lock()
		s := h.openStream(StreamInfo{Kind: item.kind, Rate: item.rate}, routing.Source{})
		h.publish(s, f)
		h.mu.Unlock()
		mustPlugin(t, h.viewSource(ref, s.ID, true))
		d, e := h.viewData(ref)
		mustPlugin(t, e)
		if len(d.Streams) != 1 || len(d.Streams[0].Samples) != 0 {
			t.Fatal("授权前的帧被回放")
		}
		h.mu.Lock()
		h.publish(s, f)
		h.mu.Unlock()
		d, e = h.viewData(ref)
		mustPlugin(t, e)
		stream := d.Streams[0]
		if stream.Kind != item.kind || stream.Rate != item.rate || len(stream.Samples) != 1 || string(stream.Samples[0].Value) != item.value {
			t.Fatal("媒体帧失真", stream)
		}
		other := ref
		other.View = "other"
		d, e = h.viewData(other)
		mustPlugin(t, e)
		if len(d.Streams) != 0 {
			t.Fatal("同插件的其他页面读到了未经允许的来源")
		}
		mustPlugin(t, h.viewSource(ref, s.ID, false))
	}
}
