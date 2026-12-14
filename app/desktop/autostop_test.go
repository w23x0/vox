package desktop

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 录音时长上限可调、说完静音自动结束（缺省关，开口之前不结束）、和手动结束 / 取消 / 热键同时发生、设置重启后还在。
func TestAutoStopSettings(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	st := h.core.State().Settings
	if st.MaxSeconds != 300 || st.SilenceStopMs != 0 || !st.CleanAudio {
		t.Fatalf("缺省：%+v", st)
	}
	for _, bad := range []map[string]int{{"maxSeconds": 5}, {"maxSeconds": 5000}, {"silenceStopMs": 100}, {"silenceStopMs": 60000}} {
		if err := h.callErr("updateSettings", bad); err == nil {
			t.Fatalf("应当拒绝 %v", bad)
		}
	}
	h.call("updateSettings", map[string]int{"maxSeconds": 60, "silenceStopMs": 1500})
	if st, err := newSettingsStore(filepath.Join(h.dir, "config")).get(); err != nil || st.MaxSeconds != 60 || st.SilenceStopMs != 1500 {
		t.Fatalf("没存下来：%+v %v", st, err)
	}
	// 新的上限对下一段生效：录音的计时器和缓冲上限都按它。
	h.core.StartRecording(SourceWindow)
	h.core.dict.mu.Lock()
	r := h.core.dict.rec
	h.core.dict.mu.Unlock()
	if r == nil || r.max != time.Minute {
		t.Fatalf("录音上限：%+v", r)
	}
	h.core.CancelDictation()
}

func TestMaxRecordingStops(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	before := h.core.Dictation().Last
	h.core.StartRecording(SourceHotkey)
	time.Sleep(400 * time.Millisecond)
	h.core.dict.mu.Lock()
	r := h.core.dict.rec
	h.core.dict.mu.Unlock()
	r.timer.Reset(time.Millisecond) // 不等 300 秒：让上限的计时器现在就到点
	res := h.waitResult(before)
	if !res.OK || !strings.Contains(res.Message, "录音到了 300 秒上限，自动结束") || h.up.count() != 1 {
		t.Fatalf("到上限：%+v", res)
	}
	if e := h.history().Entries[0]; !strings.Contains(e.Delivery, "上限") {
		t.Fatalf("历史里要写明自动结束：%+v", e)
	}
}

func TestSilenceAutoStop(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.call("updateSettings", map[string]any{"silenceStopMs": 500, "hotkeyMode": "toggle", "output": "history"})

	// 开口之前一直静音：不自动结束。
	h.rec.set(func(f *fakeRecorder) { f.tone = false })
	before := h.core.Dictation().Last
	h.core.StartRecording(SourceHotkey)
	time.Sleep(1200 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("还没开口就结束了：%+v", s)
	}
	// 说一句，停下：静音 0.5 秒后自动结束并识别。
	h.rec.set(func(f *fakeRecorder) { f.tone = true })
	time.Sleep(600 * time.Millisecond)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("还在说话时不该结束：%+v", s)
	}
	h.rec.set(func(f *fakeRecorder) { f.tone = false })
	stopped := time.Now()
	waitState(t, h, func(s DictationStatus) bool { return s.State != "recording" })
	if d := time.Since(stopped); d < 450*time.Millisecond || d > 1500*time.Millisecond {
		t.Fatalf("静音 %v 后才结束", d)
	}
	// 用户紧接着按热键（本想结束）：不开新的一段。
	h.core.StartRecording(SourceHotkey)
	res := h.waitResult(before)
	if !res.OK || !strings.Contains(res.Message, "说完后静音 0.5 秒，自动结束") || h.up.count() != 1 || h.rec.count() != 1 {
		t.Fatalf("自动结束：%+v（上游 %d 次，开设备 %d 次）", res, h.up.count(), h.rec.count())
	}
	// 过了这一小会儿再按：正常开始。
	time.Sleep(autoStopGrace)
	h.core.StartRecording(SourceHotkey)
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("过一会儿再按应当开始：%+v", s)
	}
	h.core.CancelDictation()

	// 连续说话（中间的停顿短于设定）：不会中途结束。
	h.rec.set(func(f *fakeRecorder) { f.tone = true })
	before = h.core.Dictation().Last
	h.core.StartRecording(SourceWindow)
	for range 4 {
		time.Sleep(300 * time.Millisecond)
		h.rec.set(func(f *fakeRecorder) { f.tone = false })
		time.Sleep(250 * time.Millisecond)
		h.rec.set(func(f *fakeRecorder) { f.tone = true })
	}
	if s := h.core.Dictation(); s.State != "recording" {
		t.Fatalf("短停顿不该结束：%+v", s)
	}
	h.core.StopRecording()
	if r := h.waitResult(before); strings.Contains(r.Message, "自动结束") {
		t.Fatalf("手动结束的不该写自动结束：%+v", r)
	}
}

// 自动结束和手动结束、取消、热键同时发生：只出一个结果、只识别一次（配合 -race 跑）。
func TestAutoStopRace(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.call("updateSettings", map[string]any{"silenceStopMs": 500, "output": "history"})
	for i, other := range []func(){
		h.core.StopRecording,
		h.core.CancelDictation,
		func() { h.core.StartRecording(SourceHotkey) },
		h.core.hotkeyReleased,
	} {
		h.rec.set(func(f *fakeRecorder) { f.tone = true })
		calls := h.up.count()
		before := h.core.Dictation().Last
		h.core.StartRecording(SourceHotkey)
		time.Sleep(400 * time.Millisecond)
		h.rec.set(func(f *fakeRecorder) { f.tone = false })
		time.Sleep(450 * time.Millisecond) // 快到 0.5 秒：和自动结束撞在一起
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() { defer wg.Done(); other() }()
		}
		wg.Wait()
		// 按住说话时，自动结束之后的热键「按下」是新的一段（静音，不会自己结束），取消掉；其余情况应当已经出了结果。
		if i != 2 {
			h.waitResult(before)
		}
		time.Sleep(300 * time.Millisecond)
		h.core.CancelDictation()
		waitState(t, h, func(s DictationStatus) bool { return s.State == "idle" })
		if n := h.up.count() - calls; n > 1 {
			t.Fatalf("第 %d 种：识别了 %d 次", i, n)
		}
		time.Sleep(autoStopGrace)
	}
}

// 托盘「重新识别上一段」：和界面按钮同一条规则——开着保留、有录音、空闲时才能点；结果只复制不粘贴；失败时通知。
func TestTrayRetry(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	if m := TrayMenuFor(h.core.dictationStatus()); m.Retry {
		t.Fatal("没有保留的录音时不能重新识别")
	}
	h.call("updateSettings", map[string]bool{"keepAudio": true})
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) { w.WriteHeader(401); w.Write([]byte(`{"code":"InvalidApiKey","message":"bad"}`)) }
	})
	h.say(SourceHotkey, 400*time.Millisecond)
	if m := TrayMenuFor(h.core.dictationStatus()); !m.Retry || !m.Start || m.Stop || m.Cancel {
		t.Fatalf("保留了录音后托盘菜单：%+v", m)
	}
	// 录音时不能重新识别。
	h.core.StartRecording(SourceWindow)
	if m := TrayMenuFor(h.core.dictationStatus()); m.Retry {
		t.Fatal("录音时不能重新识别")
	}
	h.core.CancelDictation()
	h.up.set(func(u *upstream) { u.reply = nil })
	h.tools.take()
	before := h.core.Dictation().Last
	h.call("retry", map[string]string{"source": "tray"})
	if m := TrayMenuFor(h.core.dictationStatus()); m.Retry {
		t.Fatal("识别中不能再重新识别")
	}
	r := h.waitResult(before)
	if !r.OK || !strings.Contains(r.Message, "不自动粘贴") {
		t.Fatalf("托盘重新识别：%+v", r)
	}
	if got := h.tools.take(); len(got) != 1 || !strings.HasPrefix(got[0], "wl-copy:") {
		t.Fatalf("只复制：%v", got)
	}
	// 关掉保留：菜单项灰掉；这时从托盘点（菜单还没刷新）如实报错、发通知。
	h.call("updateSettings", map[string]bool{"keepAudio": false})
	if m := TrayMenuFor(h.core.dictationStatus()); m.Retry {
		t.Fatal("关掉保留后不能重新识别")
	}
	if err := h.callErr("retry", map[string]string{"source": "tray"}); err == nil {
		t.Fatal("没有保留的录音时应当报错")
	}
	if n := h.notifications(); len(n) == 0 || !strings.Contains(n[len(n)-1], "保留最近一段录音") {
		t.Fatalf("托盘重新识别失败应当通知：%v", n)
	}
}
