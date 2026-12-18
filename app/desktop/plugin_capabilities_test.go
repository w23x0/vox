package desktop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/plugin"
)

func TestCapabilityRequiresDeclaration(t *testing.T) {
	h := &pluginHost{core: &Core{}}
	r := &process{p: &installed{}}
	params := json.RawMessage(`{"summary":"标题","body":"内容"}`)
	if _, err := h.callCapability(r, "notify.show", params); err == nil || !strings.Contains(err.Error(), "没有声明") {
		t.Fatalf("未声明能力应被拒绝，实际 %v", err)
	}
	r.p.manifest.Capabilities = []string{"notify"}
	var got string
	h.core.notify = func(summary, body string) { got = summary + "：" + body }
	if _, err := h.callCapability(r, "notify.show", params); err != nil {
		t.Fatal(err)
	}
	if got != "标题：内容" {
		t.Fatalf("通知内容不对：%q", got)
	}
	if _, err := h.callCapability(r, "unknown.method", nil); err == nil {
		t.Fatal("未知能力应报错")
	}
	if _, err := h.callCapability(r, "output.copy", json.RawMessage(`{"text":"x"}`)); err == nil || !strings.Contains(err.Error(), "没有声明") {
		t.Fatalf("未声明 output 应被拒绝，实际 %v", err)
	}
}

func TestManifestCapabilities(t *testing.T) {
	m := plugin.Manifest{Version: plugin.Version, ID: "x", Name: "测试", Views: []plugin.View{{ID: "v", Name: "页", Accepts: []string{"text"}}}}
	m.Capabilities = []string{"notify"}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	m.Capabilities = []string{"notify", "notify"}
	if err := m.Validate(); err == nil {
		t.Fatal("重复能力应被拒绝")
	}
	m.Capabilities = []string{"admin"}
	if err := m.Validate(); err == nil {
		t.Fatal("未知能力应被拒绝")
	}
}
