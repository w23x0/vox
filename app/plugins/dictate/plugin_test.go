package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/w23x0/Vox/app/plugin"
)

func TestManifest(t *testing.T) {
	b, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var m plugin.Manifest
	if err := plugin.Decode(b, &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.ID != "vox.dictate" || m.Name != "dictate" || m.Entry == "" || len(m.Views) == 0 {
		t.Fatalf("清单不对：%+v", m)
	}
	// 只有模型要用户选；没给的设置都有缺省值。
	if len(m.Settings) != 1 || m.Settings[0].Kind != "model" {
		t.Fatalf("设置不对：%+v", m.Settings)
	}
	set := parseSettings(map[string]string{"model": m.Settings[0].Initial()})
	if set.Model != "qwen-audio-3.1-asr-flash" || set.Output != "paste" || set.HotkeyMode != "hold" || !set.StripPunctuation || !set.Streaming {
		t.Fatalf("缺省设置不对：%+v", set)
	}
}

func TestCleanTextAndHistory(t *testing.T) {
	for _, c := range []struct {
		in         string
		strip, brk bool
		want       string
	}{
		{"你好，世界。", false, false, "你好，世界。"},
		{"你好，世界。", true, false, "你好 世界"},
		{"你好。世界！", true, true, "你好\n世界"},
		{"it is 3.5 percent, 1,000 people", true, true, "it is 3.5 percent 1,000 people"},
		{"don't stop", true, false, "don't stop"},
		{" a  \n b ", true, false, "a\nb"},
	} {
		if got := cleanText(c.in, c.strip, c.brk); got != c.want {
			t.Fatalf("cleanText(%q)=%q，想要 %q", c.in, got, c.want)
		}
	}
	path := filepath.Join(t.TempDir(), "vox", "dictate", "history.jsonl")
	h := newHistoryStore(path)
	a, err := h.append(historyEntry{Text: "晚上买牛奶", Delivery: "已复制到剪贴板"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.append(historyEntry{Text: "周五交报销单"}); err != nil {
		t.Fatal(err)
	}
	if p := h.list("牛奶", 0); p.All != 2 || p.Total != 1 || p.Entries[0].ID != a.ID {
		t.Fatalf("搜索历史不对：%+v", p)
	}
	if err := h.delete(a.ID); err != nil {
		t.Fatal(err)
	}
	if p := h.list("", 0); p.All != 1 || p.Entries[0].Text != "周五交报销单" {
		t.Fatalf("删除历史不对：%+v", p)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("历史文件权限：%v %v", fi, err)
	}
	if _, err := h.append(historyEntry{Text: "第三条"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.append(historyEntry{Text: "第四条"}); err != nil {
		t.Fatal(err)
	}
	if n, err := h.trim(2); err != nil || n != 1 {
		t.Fatalf("裁剪历史：%d %v", n, err)
	}
	raw, _ := os.ReadFile(path)
	var lines []historyEntry
	for _, line := range splitLines(raw) {
		var e historyEntry
		if json.Unmarshal([]byte(line), &e) == nil {
			lines = append(lines, e)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("裁剪后应留两条：%s", raw)
	}
}

func splitLines(b []byte) []string {
	var out []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, string(b[start:i]))
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, string(b[start:]))
	}
	return out
}
