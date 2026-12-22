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

	"github.com/w23x0/Vox/app/plugin"
)

type dictateView struct {
	Dictation struct {
		State     string  `json:"state"`
		Source    string  `json:"source,omitempty"`
		Live      bool    `json:"live,omitempty"`
		Preview   string  `json:"preview,omitempty"`
		Level     float64 `json:"level"`
		Retryable bool    `json:"retryable,omitempty"`
		Last      *struct {
			OK       bool   `json:"ok"`
			Text     string `json:"text,omitempty"`
			Message  string `json:"message"`
			Warning  bool   `json:"warning,omitempty"`
			EntryID  string `json:"entryId,omitempty"`
			CanRetry bool   `json:"canRetry,omitempty"`
		} `json:"last,omitempty"`
	} `json:"dictation"`
	Hotkey struct {
		Supported    bool   `json:"supported"`
		Reason       string `json:"reason,omitempty"`
		Checking     bool   `json:"checking"`
		Active       bool   `json:"active"`
		Trigger      string `json:"trigger,omitempty"`
		CanConfigure bool   `json:"canConfigure"`
		Error        string `json:"error,omitempty"`
	} `json:"hotkey"`
	HotkeyMode string `json:"hotkeyMode"`
	Model      string `json:"model"`
	Query      string `json:"query"`
	History    struct {
		Path    string `json:"path"`
		Entries []struct {
			ID       string `json:"id"`
			Text     string `json:"text"`
			Error    string `json:"error,omitempty"`
			Delivery string `json:"delivery,omitempty"`
			Model    string `json:"model"`
			Retry    bool   `json:"retry,omitempty"`
			Realtime bool   `json:"realtime,omitempty"`
		} `json:"entries"`
		Total  int `json:"total"`
		All    int `json:"all"`
		Broken int `json:"broken"`
	} `json:"history"`
	Problem string `json:"problem,omitempty"`
}

func dictatePackage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"plugin.json", "dictate.html", "dictate.css", "dictate.js"} {
		raw, err := os.ReadFile(filepath.Join("../plugins/dictate", name))
		mustPlugin(t, err)
		if name == "plugin.json" {
			raw = withTestSettings(t, raw)
		}
		mustPlugin(t, os.WriteFile(filepath.Join(dir, name), raw, 0o600))
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "dictate"), "../plugins/dictate")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return dir
}

// withTestSettings 补上清单里暂时没开放的设置，好测插件里已有的行为；再加一个本地假服务用的实时模型。
func withTestSettings(t *testing.T, raw []byte) []byte {
	t.Helper()
	var m plugin.Manifest
	mustPlugin(t, json.Unmarshal(raw, &m))
	m.Settings[0].Models = append(m.Settings[0].Models, "qwen3-asr-flash-realtime")
	for id := range dictateSettings("", nil) {
		if id != "model" {
			m.Settings = append(m.Settings, plugin.Setting{ID: id, Label: id})
		}
	}
	b, err := json.Marshal(m)
	mustPlugin(t, err)
	return b
}

func dictateSettings(model string, over map[string]string) map[string]string {
	s := map[string]string{
		"model":            model,
		"language":         "",
		"output":           "paste",
		"stripPunctuation": "true",
		"sentenceBreak":    "false",
		"hotkeyMode":       "hold",
		"microphone":       "",
		"historyLimit":     "0",
		"maxSeconds":       "300",
		"keepAudio":        "false",
		"cleanAudio":       "true",
		"streaming":        "true",
		"silenceStopMs":    "0",
	}
	for k, v := range over {
		s[k] = v
	}
	return s
}

func awaitDictate(t *testing.T, h *pluginHost, ref ViewRef, ok func(dictateView) bool) dictateView {
	t.Helper()
	var v dictateView
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		d, err := h.viewData(ref)
		if err != nil {
			continue
		}
		v = dictateView{}
		if len(d.Value) == 0 || json.Unmarshal(d.Value, &v) != nil {
			continue
		}
		if ok(v) {
			return v
		}
	}
	raw, _ := json.Marshal(v)
	t.Fatalf("dictate 视图没有到达预期状态：%s", raw)
	return v
}

func awaitDictateView(t *testing.T, h *pluginHost, id string, oldInstance uint64) ViewRef {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w := h.snapshot()
		p := getPlugin(w, id)
		if p.Ready && len(p.Views) > 0 && p.Views[0].Instance != oldInstance {
			return p.Views[0].ViewRef
		}
		if time.Now().After(deadline) {
			t.Fatalf("dictate 插件没有重启就绪：%+v", p)
		}
	}
}

func awaitHotkeySubscriber(t *testing.T, h *pluginHost) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		h.mu.Lock()
		ok := h.hotkeySubs["vox.dictate/dictate"].proc != nil
		h.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dictate 插件没有订阅热键")
		}
	}
}

// 完整走真实插件进程：安装启动、热键按住录音、宿主麦克风/模型/输出/通知能力，
// 插件自己的历史文件、查询复制删除、重新识别、窗口录音、toggle 和失败通知。
func TestDictatePluginFlow(t *testing.T) {
	noPortal(t)
	dataDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataDir)
	h := newHarness(t)
	ph := h.core.plugins
	pkg := dictatePackage(t)
	id, err := ph.install(pkg)
	mustPlugin(t, err)
	if id != "vox.dictate" {
		t.Fatalf("插件标识不对：%s", id)
	}
	on := true
	mustPlugin(t, ph.configure(id, &on, dictateSettings(h.model, nil), false))
	ref := testView(t, ph, id)
	if b, err := ph.viewBundle(ref); err != nil || b.HTML == "" || b.CSS == "" || b.Script == "" || !b.Interactive {
		t.Fatalf("dictate 插件页面文件没有装进来：%+v %v", b, err)
	}
	awaitHotkeySubscriber(t, ph)
	awaitDictate(t, ph, ref, func(v dictateView) bool { return !v.Hotkey.Checking })

	// 热键按住说话，松开后整段识别、粘贴并记进插件历史。
	if !ph.sendHotkey("vox.dictate/dictate", true) {
		t.Fatal("热键按下没有交给插件")
	}
	awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "recording" && v.Dictation.Source == "hotkey"
	})
	time.Sleep(400 * time.Millisecond)
	if !ph.sendHotkey("vox.dictate/dictate", false) {
		t.Fatal("热键松开没有交给插件")
	}
	v := awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.Dictation.Last != nil && v.History.Total == 1
	})
	if !v.Dictation.Last.OK || v.Dictation.Last.Text != "你好 世界" || v.Dictation.Last.Message != "已粘贴（ydotool）" {
		t.Fatalf("识别结果不对：%+v", v.Dictation.Last)
	}
	if got := h.tools.take(); len(got) != 2 || got[0] != "wl-copy:你好 世界" || got[1] != "ydotool" {
		t.Fatalf("应先复制再粘贴：%v", got)
	}
	entry := v.History.Entries[0]
	if entry.Text != "你好 世界" || entry.Delivery != "已粘贴（ydotool）" || !strings.Contains(entry.Model, "qwen-audio-3.1-asr-flash") ||
		entry.ID != v.Dictation.Last.EntryID || v.Model != h.model {
		t.Fatalf("插件历史或页面状态不对：%+v %+v", entry, v)
	}
	histPath := filepath.Join(dataDir, "vox", "dictate", "history.jsonl")
	if fi, err := os.Stat(histPath); err != nil || fi.Mode().Perm() != 0o600 || v.History.Path != histPath {
		t.Fatalf("插件历史文件不对：%v %v path=%s", fi, err, v.History.Path)
	}

	// 页面查询、复制、删除和错误操作的提示。
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"query":"牛奶"}`)))
	v = awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Query == "牛奶" && v.History.Total == 0 })
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"query":""}`)))
	v = awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Query == "" && v.History.Total == 1 })
	entryID := v.History.Entries[0].ID
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"copy":"`+entryID+`"}`)))
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got := h.tools.take(); len(got) == 1 && got[0] == "wl-copy:你好 世界" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("页面复制没有写剪贴板")
		}
	}
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"delete":"`+entryID+`"}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool { return v.History.Total == 0 })
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"unknown":1}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Problem != "" })

	// 改设置会重启插件进程；保留录音后可从页面重新识别，只复制不粘贴。
	mustPlugin(t, ph.configure(id, nil, dictateSettings(h.model, map[string]string{
		"output": "clipboard", "keepAudio": "true",
	}), false))
	old := ref.Instance
	ref = awaitDictateView(t, ph, id, old)
	awaitHotkeySubscriber(t, ph)
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"start"}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "recording" && v.Dictation.Source == "window"
	})
	time.Sleep(400 * time.Millisecond)
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"stop"}`)))
	v = awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.History.Total == 1 && v.Dictation.Last != nil
	})
	if !v.Dictation.Last.OK || v.History.Entries[0].Delivery != "已复制到剪贴板" || !v.Dictation.Retryable {
		t.Fatalf("窗口录音或保留录音不对：%+v", v)
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("只复制模式调用了错误工具：%v", got)
	}
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"retry":true}`)))
	v = awaitDictate(t, ph, ref, func(v dictateView) bool { return v.History.Total == 2 && v.Dictation.State == "idle" })
	if !v.History.Entries[0].Retry || !strings.HasPrefix(v.History.Entries[0].Delivery, "重新识别，") {
		t.Fatalf("重新识别没有记进历史：%+v", v.History.Entries[0])
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("重新识别输出不对：%v", got)
	}

	// toggle 热键用法：按一下开始，再按一下结束，松开不管。
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"hotkeyMode":"toggle"}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool { return v.HotkeyMode == "toggle" })
	if !ph.sendHotkey("vox.dictate/dictate", true) {
		t.Fatal("toggle 按下没有交给插件")
	}
	awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Dictation.State == "recording" })
	ph.sendHotkey("vox.dictate/dictate", false)
	time.Sleep(100 * time.Millisecond)
	v = awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Dictation.State == "recording" })
	time.Sleep(350 * time.Millisecond)
	ph.sendHotkey("vox.dictate/dictate", true)
	awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.History.Total == 3
	})
	h.tools.take()

	// 选的模型没有渠道配置时失败并调用宿主通知，不换成别的模型。
	mustPlugin(t, ph.configure(id, nil, dictateSettings("qwen-audio-3.1-asr-flash-streaming", map[string]string{
		"output": "history", "keepAudio": "true",
	}), false))
	old = ref.Instance
	ref = awaitDictateView(t, ph, id, old)
	awaitHotkeySubscriber(t, ph)
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"start"}`)))
	v = awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.Last != nil && !v.Dictation.Last.OK
	})
	if !strings.Contains(v.Dictation.Last.Message, "qwen-audio-3.1-asr-flash-streaming") {
		t.Fatalf("失败原因不对：%+v", v.Dictation.Last)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		found := false
		for _, n := range h.notifications() {
			if strings.Contains(n, "qwen-audio-3.1-asr-flash-streaming") {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("失败没有发桌面通知：%v", h.notifications())
		}
	}
}

// 说完静音自动结束：先说话再有声静音够久，插件自己停下并识别。
func TestDictatePluginSilenceStop(t *testing.T) {
	noPortal(t)
	dataDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataDir)
	h := newHarness(t)
	ph := h.core.plugins
	pkg := dictatePackage(t)
	id, err := ph.install(pkg)
	mustPlugin(t, err)
	on := true
	settings := dictateSettings(h.model, map[string]string{"output": "clipboard", "silenceStopMs": "600"})
	mustPlugin(t, ph.configure(id, &on, settings, false))
	ref := testView(t, ph, id)

	h.rec.set(func(r *fakeRecorder) { r.tone = true })
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"start"}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool { return v.Dictation.State == "recording" })
	time.Sleep(400 * time.Millisecond)
	h.rec.set(func(r *fakeRecorder) { r.tone = false })
	v := awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.History.Total == 1 && v.Dictation.Last != nil
	})
	if !v.Dictation.Last.OK || v.Dictation.Last.Text != "你好 世界" || !strings.Contains(v.Dictation.Last.Message, "说完后静音") {
		t.Fatalf("静音自动结束结果不对：%+v", v.Dictation.Last)
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("静音自动结束的输出不对：%v", got)
	}
}
