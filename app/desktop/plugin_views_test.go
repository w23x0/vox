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

// 只用清单测试本地读取授权，无需安装界面或启动子进程。
func installReader(t *testing.T, h *pluginHost) string {
	t.Helper()
	dir := t.TempDir()
	m := plugin.Manifest{
		ID: "test.reader", Version: plugin.Version, Name: "本机接收端",
		Views:    []plugin.View{{ID: "read", Name: "字幕", Accepts: []string{"captions"}}},
		Settings: []plugin.Setting{{ID: "label", Label: "备注"}},
	}
	b, err := json.Marshal(m)
	mustPlugin(t, err)
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "plugin.json"), b, 0600))
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "ignored"), []byte("private"), 0600))
	return installExample(t, h, dir)
}

func TestViewPackageAndRestart(t *testing.T) {
	h := testHost(t, t.TempDir())
	pkg := t.TempDir()
	for _, views := range []string{
		`[{"id":"read","name":"空"}]`,
		`[{"id":"read","name":"旧字段","accepts":["text"],"overlay":true}]`,
		`[{"id":"read","name":"缺文件","html":"index.html"}]`,
		`[{"id":"read","name":"目录外","html":"../index.html"}]`,
		`[{"id":"read","name":"只有脚本","accepts":["text"],"script":"app.js"}]`,
		`[{"id":"read","name":"甲","accepts":["text"]},{"id":"read","name":"乙","accepts":["voice"]}]`,
	} {
		raw := `{"version":1,"id":"invalid","name":"无效声明","views":` + views + `}`
		mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), []byte(raw), 0600))
		if _, err := h.install(pkg); err == nil {
			t.Fatalf("接受了无效声明 %s", views)
		}
	}
	id := installReader(t, h)
	if _, err := os.Stat(filepath.Join(h.dir(id), "ignored")); !os.IsNotExist(err) {
		t.Fatal("复制了未声明文件")
	}
	enabledPlugin(t, h, id, true)
	r := testView(t, h, id)
	if h.viewEvent(r, json.RawMessage(`"command"`)) == nil {
		t.Fatal("无进程的视图获得了命令管道")
	}
	enabledPlugin(t, h, id, false)
	enabledPlugin(t, h, id, true)
	if _, err := h.viewData(r); err == nil {
		t.Fatal("仍在给旧实例提供数据")
	}
}

// 页面文件只来自清单声明，停用后旧页面拿不到内容。
func TestViewBundle(t *testing.T) {
	h := testHost(t, t.TempDir())
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		mustPlugin(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0600))
	}
	write("plugin.json", `{"version":1,"id":"test.page","name":"自带页面","views":[{"id":"main","name":"页面","html":"body.html","script":"app.js"}]}`)
	write("body.html", "<main>my view</main>")
	write("ignored", "private")
	mustPlugin(t, os.Symlink(filepath.Join(dir, "ignored"), filepath.Join(dir, "app.js")))
	if _, err := h.install(dir); err == nil {
		t.Fatal("复制了链接到其他文件的脚本")
	}
	mustPlugin(t, os.Remove(filepath.Join(dir, "app.js")))
	write("app.js", "window.vox.onUpdate(() => {})")
	id := installExample(t, h, dir)
	if _, err := os.Stat(filepath.Join(h.dir(id), "ignored")); !os.IsNotExist(err) {
		t.Fatal("复制了未声明文件")
	}
	enabledPlugin(t, h, id, true)
	ref := testView(t, h, id)
	page, err := h.viewBundle(ref)
	mustPlugin(t, err)
	if page.HTML != "<main>my view</main>" || page.Script == "" || page.Interactive {
		t.Fatal(page)
	}
	enabledPlugin(t, h, id, false)
	enabledPlugin(t, h, id, true)
	if _, err := h.viewBundle(ref); err == nil {
		t.Fatal("仍在给旧实例提供页面")
	}
	reader := installReader(t, h)
	enabledPlugin(t, h, reader, true)
	if _, err := h.viewBundle(testView(t, h, reader)); err == nil {
		t.Fatal("只有数据的视图给出了空页面")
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
		t.Fatal("视图取得未声明类型")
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
	settings["label"] = "本机"
	mustPlugin(t, h.configure(display.ref.ID, nil, settings, false))
	if d := data(); len(d.Streams) != 2 || d.Settings["label"] != "本机" {
		t.Fatal("修改备注导致订阅丢失")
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
		t.Fatal("转给了未声明的视图")
	}
	if h.viewEvent(ref, json.RawMessage(`"`+strings.Repeat("a", 65536)+`"`)) == nil {
		t.Fatal("未拦截超长指令")
	}
	msg := json.RawMessage(`{"write":"hello","op":"pauseSending","id":"other"}`)
	mustPlugin(t, h.viewEvent(ref, msg))
	awaitWorkspace(t, h, func(w Workspace) bool { return len(readBook(h, w, id)) == 1 })
	if h.snapshot().Paused {
		t.Fatal("视图伪造了宿主方法")
	}
	if b, _ := json.Marshal(h.snapshot()); strings.Contains(string(b), "hello") {
		t.Fatal("视图内容混入状态通知")
	}
	enabledPlugin(t, h, id, false)
	enabledPlugin(t, h, id, true)
	_ = testView(t, h, id)
	if h.viewEvent(ref, msg) == nil {
		t.Fatal("旧视图仍能操作新进程")
	}
}

// Go 宿主直接取得返回值，修改自己的副本不能改变授权规则或其他订阅者的内容。
func TestEmbeddedPluginSnapshots(t *testing.T) {
	noPortal(t)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	core, err := New(Options{})
	mustPlugin(t, err)
	defer core.Close()
	core.Start()
	call := func(method string, params any) any {
		t.Helper()
		raw, err := json.Marshal(params)
		mustPlugin(t, err)
		result, err := core.Call(method, raw)
		mustPlugin(t, err)
		return result
	}
	path, err := filepath.Abs("../plugins/notebook")
	mustPlugin(t, err)
	call("installPlugin", map[string]string{"path": path})
	const id = "vox.notebook"
	call("enablePlugin", map[string]any{"id": id, "enabled": true})
	w := awaitWorkspace(t, core.plugins, func(w Workspace) bool {
		return len(w.Streams) == 1 && len(getPlugin(w, id).Views) == 1
	})
	book := getPlugin(w, id)
	ref := book.Views[0].ViewRef
	reader := selectDisplay(t, core.plugins, w.Streams[0].ID)
	call("viewEvent", map[string]any{"id": id, "instance": ref.Instance, "view": ref.View, "value": map[string]string{"write": "第一句"}})
	awaitWorkspace(t, core.plugins, func(w Workspace) bool {
		return reader.has("第一句") && len(readBook(core.plugins, w, id)) == 1
	})

	book.Manifest.Outputs[0].Scope = plugin.Public
	getPlugin(call("workspace", nil).(Workspace), reader.ref.ID).Manifest.Views[0].Accepts[0] = "voice"
	call("viewData", ref).(ViewData).Value[0] = '!'
	call("viewData", reader.ref).(ViewData).Streams[0].Samples[0].Value[0] = '!'
	w = call("workspace", nil).(Workspace)
	if getPlugin(w, id).Manifest.Outputs[0].Scope != plugin.Local ||
		getPlugin(w, reader.ref.ID).Manifest.Views[0].Accepts[0] != "captions" ||
		len(readBook(core.plugins, w, id)) != 1 || !reader.has("第一句") {
		t.Fatal("修改快照影响了宿主内部的清单或内容")
	}
}

// 非文字内容以原编码送入用户选定的视图。未授予显示权时不保留这类帧。
func TestViewMedia(t *testing.T) {
	h := testHost(t, t.TempDir())
	dir := t.TempDir()
	m := plugin.Manifest{ID: "media", Version: 1, Name: "Media", Views: []plugin.View{
		{ID: "monitor", Name: "Monitor", Accepts: []string{"voice", "image", "text"}},
		{ID: "other", Name: "Other", Accepts: []string{"image"}},
	}}
	manifest, err := json.Marshal(m)
	mustPlugin(t, err)
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "plugin.json"), manifest, 0600))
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
			t.Fatal("同插件的其他视图读到了未经允许的来源")
		}
		mustPlugin(t, h.viewSource(ref, s.ID, false))
	}
}
