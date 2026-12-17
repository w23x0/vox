package desktop

import (
	"encoding/json"
	"os"
	"testing"
)

func TestPersonalLanguageSettings(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Options{ConfigDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Call("setPersonalLanguage", json.RawMessage(`{"language":" ZH-Hant "}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{}`, `{"language":null}`, `{"language":"../en"}`, `{"language":"en","target":"other"}`} {
		if _, err = c.Call("setPersonalLanguage", json.RawMessage(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, err = c.requestListening(ListenOptions{Program: "game", UsePersonalLanguage: true, Language: "en"}); err == nil {
		t.Fatal("同时指定了两种语言")
	}
	h := newPluginHost(t.Context(), dir, nil)
	defer h.close()
	if w := h.snapshot(); w.PersonalLanguage != "zh-hant" || w.Problem != "" {
		t.Fatal(w)
	}
	// 模拟配置文件被目录替换，写盘失败时不得更新内存。
	if err := os.Remove(h.config()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.config(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := h.setPersonalLanguage("ja"); err == nil || h.snapshot().PersonalLanguage != "zh-hant" {
		t.Fatal("保存失败却改变偏好")
	}
}
