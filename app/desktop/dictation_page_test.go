//go:build linux

package desktop

import (
	"encoding/json"
	"testing"
	"time"
)

// 语音输入页和插件页用同样的方法取状态、发操作，并且不能被停用、移除或写进插件配置。
func TestDictationPage(t *testing.T) {
	noPortal(t)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	core, err := New(Options{})
	mustPlugin(t, err)
	defer core.Close()
	for _, text := range []string{"晚上记得买牛奶", "周五交报销单"} {
		_, err := core.history.Append(HistoryEntry{Time: time.Now(), Text: text})
		mustPlugin(t, err)
	}
	core.Start()
	h := core.plugins
	ref := testView(t, h, dictationPageID)
	await := func(what string, ok func(dictationPageValue) bool) dictationPageValue {
		t.Helper()
		var v dictationPageValue
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			d, err := h.viewData(ref)
			mustPlugin(t, err)
			v = dictationPageValue{}
			if len(d.Value) > 0 {
				mustPlugin(t, json.Unmarshal(d.Value, &v))
			}
			if ok(v) {
				return v
			}
		}
		t.Fatalf("%s：%+v", what, v)
		return v
	}
	send := func(raw string) { t.Helper(); mustPlugin(t, h.viewEvent(ref, json.RawMessage(raw))) }

	v := await("没有给出历史", func(v dictationPageValue) bool { return v.History.Total == 2 })
	send(`{"query":"牛奶"}`)
	await("没有按搜索过滤", func(v dictationPageValue) bool { return v.Query == "牛奶" && v.History.Total == 1 })
	send(`{"query":""}`)
	send(`{"delete":"` + v.History.Entries[0].ID + `"}`)
	await("没有删掉", func(v dictationPageValue) bool { return v.Query == "" && v.History.Total == 1 })
	send(`{"record":"dance"}`)
	await("错误操作没有说明原因", func(v dictationPageValue) bool { return v.Problem != "" })
	if h.viewEvent(ref, json.RawMessage(`{"unknown":1}`)) == nil {
		t.Fatal("悄悄忽略了不认识的操作")
	}

	off := false
	if h.configure(dictationPageID, &off, nil, false) == nil || h.configure(dictationPageID, nil, nil, true) == nil {
		t.Fatal("自带页面被停用或移除")
	}
	mustPlugin(t, h.setPersonalLanguage("zh"))
	again := newPluginHost(t.Context(), h.root, func(string, any) {})
	defer again.close()
	if again.problem != "" || again.plugins[dictationPageID] != nil {
		t.Fatal("自带页面写进了插件配置", again.problem)
	}
}
