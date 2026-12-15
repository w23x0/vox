package desktop

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/transcribe"
)

func checkOf(d Diagnosis, name string) Check {
	for _, c := range d.Checks {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

// 自检：用已有的状态逐项给出结论和提示，不调识别服务、不碰剪贴板。
func TestDiagnose(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	waitHotkey(t, h, func(s HotkeyState) bool { return !s.Checking })
	calls := h.up.count()
	d := h.call("diagnose", nil).(Diagnosis)
	if c := checkOf(d, "识别模型"); c.Status != "ok" || !strings.Contains(c.Detail, "qwen-audio-3.1-asr-flash") || d.Model == "" {
		t.Fatalf("识别模型：%+v", c)
	}
	if c := checkOf(d, "麦克风"); c.Status != "error" || c.Hint == "" {
		t.Fatalf("音频服务连不上：%+v", c)
	}
	if c := checkOf(d, "全局热键"); c.Status != "warn" || !strings.Contains(c.Hint, "StartRecording") {
		t.Fatalf("热键不支持：%+v", c)
	}
	if c := checkOf(d, "剪贴板 / 粘贴"); c.Status != "ok" {
		t.Fatalf("工具：%+v", c)
	}
	if c := checkOf(d, "托盘"); c.Status != "warn" {
		t.Fatalf("托盘：%+v", c)
	}

	h.rec.set(func(f *fakeRecorder) { f.mics = []audio.Device{{ID: "m1", Name: "内置麦克风", Default: true}} })
	h.call("updateSettings", map[string]string{"microphone": "gone"})
	if c := checkOf(h.core.Diagnose(), "麦克风"); c.Status != "error" || !strings.Contains(c.Detail, "gone") {
		t.Fatalf("选的设备不在：%+v", c)
	}
	h.call("updateSettings", map[string]string{"microphone": ""})
	if c := checkOf(h.core.Diagnose(), "麦克风"); c.Status != "ok" || !strings.Contains(c.Detail, "内置麦克风") {
		t.Fatalf("麦克风：%+v", c)
	}

	h.tools.set(func(f *fakeTools) { f.missing = map[string]bool{"ydotool": true, "wtype": true} })
	if c := checkOf(h.core.Diagnose(), "剪贴板 / 粘贴"); c.Status != "warn" || !strings.Contains(c.Hint, "ydotool") {
		t.Fatalf("缺粘贴工具：%+v", c)
	}
	h.call("updateSettings", map[string]string{"output": "history"})
	if c := checkOf(h.core.Diagnose(), "剪贴板 / 粘贴"); c.Status != "ok" {
		t.Fatalf("只记历史时用不到工具：%+v", c)
	}

	h.call("clearKey", map[string]string{"id": h.channel})
	d = h.core.Diagnose()
	if c := checkOf(d, "识别模型"); c.Status != "error" || !strings.Contains(c.Hint, "密钥") || d.Model != "" {
		t.Fatalf("没填密钥：%+v", c)
	}
	if h.up.count() != calls || len(h.tools.take()) != 0 {
		t.Fatal("自检不该调识别服务、碰剪贴板")
	}
}

// 识别通路测试：只在调用时发一段合成的正弦音；不记历史、不粘贴、不保留录音；报错里不出现密钥原文。
func TestModelTest(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.call("updateSettings", map[string]bool{"keepAudio": true})
	h.tools.take()
	args := map[string]string{"target": h.core.Diagnose().Target}
	r := h.call("testModel", args).(ModelTest)
	if !r.OK || r.Text != "你好，世界。" || !strings.Contains(r.Message, "通路正常") || h.up.count() != 1 {
		t.Fatalf("测试：%+v", r)
	}
	h.up.mu.Lock()
	wav := h.up.lastWAV
	h.up.mu.Unlock()
	if pcm, err := transcribe.PCMFromWAV(wav, 16000); err != nil || len(pcm) != 32000 || string(pcm) != string(testTone(16000)) {
		t.Fatalf("送出的应当是 1 秒合成音：%d %v", len(pcm), err)
	}
	if h.history().All != 0 || len(h.tools.take()) != 0 || h.rec.count() != 0 || h.core.State().KeptAudio != nil {
		t.Fatal("测试不该记历史、碰剪贴板、录音或保留录音")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "data", "kept-audio")); !os.IsNotExist(err) {
		t.Fatal("不该建保留录音的目录")
	}

	// 服务商回显密钥：界面上看到的是 ***。
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) {
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"InvalidApiKey","message":"Invalid API-key provided: sk-test-123"}`)
		}
	})
	r = h.call("testModel", args).(ModelTest)
	if r.OK || strings.Contains(r.Message, "sk-test-123") || !strings.Contains(r.Message, "***") || !strings.Contains(r.Message, "密钥") {
		t.Fatalf("失败：%+v", r)
	}
	if h.history().All != 0 {
		t.Fatal("失败的测试也不记历史")
	}
	// 同一时刻只测一次。
	h.core.testing.Store(true)
	if err := h.callErr("testModel", args); err == nil {
		t.Fatal("正在测时应当拒绝")
	}
	h.core.testing.Store(false)
	// 参数多了报错，不悄悄忽略。
	if err := h.callErr("testModel", map[string]any{"model": "x"}); err == nil {
		t.Fatal("多余参数应当报错")
	}
}

func TestModelTestChecksSelectionAndKeepsKeyPrivate(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	args := map[string]string{"target": h.core.Diagnose().Target}
	if h.callErr("testModel", nil) == nil {
		t.Fatal("没有检查测试目标就调用了模型")
	}
	h.call("updateSettings", map[string]string{"language": "zh"})
	if h.callErr("testModel", args) == nil || h.up.count() != 0 {
		t.Fatal("不能带着旧界面的确认调用已变更的配置")
	}
	args["target"] = h.core.Diagnose().Target
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) {
			if err := h.core.SetKey(h.channel, "another-fake-key"); err != nil {
				t.Error(err)
			}
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"InvalidApiKey","message":"sk-test-123"}`)
		}
	})
	r := h.call("testModel", args).(ModelTest)
	if r.OK || strings.Contains(r.Message, "sk-test-123") || !strings.Contains(r.Message, "***") {
		t.Fatal("测试期间更换密钥也应遮住服务商回显的旧密钥")
	}
	if h.callErr("testModel", args) == nil || h.up.count() != 1 {
		t.Fatal("不能用旧检查结果测试新密钥")
	}
}
