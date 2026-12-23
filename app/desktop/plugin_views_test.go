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
	pkg := t.TempDir()
	mustPlugin(t, os.WriteFile(filepath.Join(pkg, "body.html"), []byte("<main></main>"), 0600))
	for _, views := range []string{
		`[{"id":"read","name":"空"}]`,
		`[{"id":"read","name":"旧字段","html":"body.html","overlay":true}]`,
		`[{"id":"read","name":"旧字段","html":"body.html","accepts":["text"]}]`,
		`[{"id":"read","name":"缺文件","html":"index.html"}]`,
		`[{"id":"read","name":"目录外","html":"../index.html"}]`,
		`[{"id":"read","name":"只有脚本","script":"app.js"}]`,
		`[{"id":"read","name":"甲","html":"body.html"},{"id":"read","name":"乙","html":"body.html"}]`,
	} {
		raw := `{"version":1,"id":"invalid","name":"无效声明","views":` + views + `}`
		mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), []byte(raw), 0600))
		if _, err := h.install(pkg); err == nil {
			t.Fatalf("接受了无效声明 %s", views)
		}
	}
	raw := `{"version":1,"id":"test.static","name":"静态页","views":[{"id":"read","name":"页","html":"body.html"}]}`
	mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), []byte(raw), 0600))
	id := installExample(t, h, pkg)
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
}

// 预览原位更新，定稿后迟到的预览不算数。两场里编号相同的句子互不影响，结束后不再给出。
func TestCaptionLines(t *testing.T) {
	h := testHost(t, t.TempDir())
	open := func(session, speaker string) *liveStream {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.openStream(StreamInfo{Kind: "captions", Session: session}, routing.Source{Session: session, Speaker: speaker})
	}
	emit := func(s *liveStream, text string, final bool) {
		b, _ := json.Marshal(contract.Caption{ID: "same", Role: contract.CaptionTarget, Text: text, Final: final})
		f, err := plugin.Frame("captions", b)
		mustPlugin(t, err)
		h.mu.Lock()
		h.publish(s, f)
		h.mu.Unlock()
	}
	a, b := open("a", "甲"), open("b", "乙")
	one, two := displayTest{h, a.ID}, displayTest{h, b.ID}
	emit(a, "第一句预览", false)
	emit(b, "另一场", true)
	if !one.has("第一句预览") {
		t.Fatal("没有收到预览")
	}
	mustPlugin(t, h.pause(true))
	emit(a, "第一句定稿", true)
	emit(a, "迟到", false)
	if !one.has("第一句定稿") || len(one.lines()) != 1 || !two.has("另一场") || len(two.lines()) != 1 {
		t.Fatal("同编号内容冲突，或迟到的预览盖掉了定稿", one.lines(), two.lines())
	}
	h.mu.Lock()
	h.closeStream(b)
	h.mu.Unlock()
	if len(two.lines()) != 0 {
		t.Fatal("结束以后还给出内容")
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

// Go 宿主直接取得返回值，修改自己的副本不能改变 Vox 内部的清单和内容。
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
	screen := displayTest{core.plugins, w.Streams[0].ID}
	call("viewEvent", map[string]any{"id": id, "instance": ref.Instance, "view": ref.View, "value": map[string]string{"write": "第一句"}})
	awaitWorkspace(t, core.plugins, func(w Workspace) bool {
		return screen.has("第一句") && len(readBook(core.plugins, w, id)) == 1
	})

	book.Manifest.Outputs[0].Scope = plugin.Public
	call("viewData", ref).(ViewData).Value[0] = '!'
	w = call("workspace", nil).(Workspace)
	if getPlugin(w, id).Manifest.Outputs[0].Scope != plugin.Local ||
		len(readBook(core.plugins, w, id)) != 1 || !screen.has("第一句") {
		t.Fatal("修改快照影响了宿主内部的清单或内容")
	}
}
