package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func awaitWorkspacePlugin(t *testing.T, c *Core, id string, ok func(PluginState) bool) PluginState {
	t.Helper()
	var last PluginState
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var w Workspace
		if err := callJSON(t, c, "workspace", nil, &w); err == nil {
			last = getPlugin(w, id)
			if ok(last) {
				return last
			}
		}
	}
	t.Fatalf("插件状态没有到达预期：%+v", last)
	return last
}

func TestPluginCapabilitiesNeedGrant(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	pkg := t.TempDir()
	manifest := map[string]any{
		"version": 1, "id": "test.caps", "name": "能力测试",
		"views":        []map[string]any{{"id": "main", "name": "页", "accepts": []string{"text"}}},
		"capabilities": []string{"notify"},
	}
	b, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(pkg, "plugin.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.callErr("installPlugin", nil); err == nil {
		t.Fatal("空参数应报错")
	}
	h.call("installPlugin", map[string]string{"path": pkg})
	h.call("enablePlugin", map[string]any{"id": "test.caps", "enabled": true})
	p := awaitWorkspacePlugin(t, h.core, "test.caps", func(p PluginState) bool { return p.Ready })
	if len(p.GrantedCapabilities) != 0 {
		t.Fatalf("安装启用后不该自动授权能力：%+v", p.GrantedCapabilities)
	}
	r := h.core.plugins.plugins["test.caps"].run
	params := json.RawMessage(`{"summary":"标题","body":"内容"}`)
	if _, err := h.core.plugins.callCapability(r, "notify.show", params); err == nil || !strings.Contains(err.Error(), "授权") {
		t.Fatalf("未授权时应拒绝调用：%v", err)
	}
	if err := h.callErr("setPluginCapabilities", map[string]any{"id": "test.caps", "capabilities": []string{"admin"}}); err == nil {
		t.Fatal("未声明能力应报错")
	}
	if err := h.callErr("setPluginCapabilities", map[string]any{"id": "test.caps"}); err == nil {
		t.Fatal("缺少能力列表应报错")
	}
	h.call("setPluginCapabilities", map[string]any{"id": "test.caps", "capabilities": []string{"notify"}})
	p = awaitWorkspacePlugin(t, h.core, "test.caps", func(p PluginState) bool { return p.Ready && len(p.GrantedCapabilities) == 1 })
	if p.GrantedCapabilities[0] != "notify" {
		t.Fatalf("授权没保存：%+v", p.GrantedCapabilities)
	}
	r = h.core.plugins.plugins["test.caps"].run
	if _, err := h.core.plugins.callCapability(r, "notify.show", params); err != nil {
		t.Fatalf("授权后应能调用：%v", err)
	}
	if n := h.notifications(); len(n) != 1 || n[0] != "内容" {
		t.Fatalf("通知没有发出：%v", n)
	}

	// 授权写进配置，重新加载后仍在。
	h2 := newPluginHost(t.Context(), filepath.Join(h.dir, "config"), nil)
	defer h2.close()
	if got := getPlugin(h2.snapshot(), "test.caps").GrantedCapabilities; len(got) != 1 || got[0] != "notify" {
		t.Fatalf("重新加载后授权丢了：%+v", got)
	}

	// 撤销后旧进程和调用都不能再用。
	h.call("setPluginCapabilities", map[string]any{"id": "test.caps", "capabilities": []string{}})
	p = awaitWorkspacePlugin(t, h.core, "test.caps", func(p PluginState) bool { return p.Ready && len(p.GrantedCapabilities) == 0 })
	if _, err := h.core.plugins.callCapability(h.core.plugins.plugins["test.caps"].run, "notify.show", params); err == nil || !strings.Contains(err.Error(), "授权") {
		t.Fatalf("撤销后应拒绝调用：%v", err)
	}
}
