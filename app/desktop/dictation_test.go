package desktop

// 语音输入的用户流程测试：假录音 → 真底座库（channel.Build、engine、transcribe、dashscope driver）→ 本地假的百炼识别接口
// → 假剪贴板 / 粘贴工具 → 历史文件。不碰真实麦克风、剪贴板、按键、通知，也不连任何真服务。
// 渠道、密钥、设置都经 Core.Call 改（和界面走同一条路），改完下一段立刻生效。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/shortcuts"
	"github.com/w23x0/Vox/transcribe"
)

const asrPath = "/api/v1/services/aigc/multimodal-generation/generation"

// fakeRecorder 在录音期间每 20 ms 交一片 PCM（tone 为 true 是 440 Hz 正弦，否则是静音）。
type fakeRecorder struct {
	mu     sync.Mutex
	tone   bool
	err    error // Record 直接报的错
	health error // stop 时报的错
	sent   []byte
	opened int
	mics   []audio.Device // nil = 列不出设备
	device string         // 最近一次录的设备
}

func (f *fakeRecorder) Microphones() ([]audio.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mics == nil {
		return nil, errors.New("没有连上音频服务（测试）")
	}
	return append([]audio.Device(nil), f.mics...), nil
}

func (f *fakeRecorder) Record(device string, rate int, onData func([]byte)) (func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if device != "" && !slices.ContainsFunc(f.mics, func(d audio.Device) bool { return d.ID == device }) {
		return nil, ErrMicrophoneGone // 和 pulseRecorder 一样：选的设备不在就报，不改录默认设备
	}
	f.device = device
	f.opened++
	f.sent = nil
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		n := 0
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			buf := make([]byte, rate/50*2)
			f.mu.Lock()
			tone := f.tone // 录音中途可以改：模拟先静音、再说话、再停下
			f.mu.Unlock()
			for i := 0; i < len(buf); i += 2 {
				var v int16
				if tone {
					v = int16(8000 * math.Sin(2*math.Pi*440*float64(n)/float64(rate)))
				}
				binary.LittleEndian.PutUint16(buf[i:], uint16(v))
				n++
			}
			f.mu.Lock()
			f.sent = append(f.sent, buf...)
			f.mu.Unlock()
			onData(buf)
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
	return func() error {
		close(stop)
		<-done
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.health
	}, nil
}

func (f *fakeRecorder) Close() {}

type delayedRecorder struct {
	opened chan struct{}
	finish chan struct{}
	err    error
	stops  atomic.Int32
}

func (r *delayedRecorder) Microphones() ([]audio.Device, error) { return nil, nil }

func (r *delayedRecorder) Record(string, int, func([]byte)) (func() error, error) {
	close(r.opened)
	<-r.finish
	if r.err != nil {
		return nil, r.err
	}
	return func() error {
		r.stops.Add(1)
		return nil
	}, nil
}

func (r *delayedRecorder) Close() {}

func TestCancelWhileOpeningRecorder(t *testing.T) {
	noPortal(t)
	for _, tc := range []struct {
		name  string
		err   error
		stops int32
	}{{"success", nil, 1}, {"failure", errors.New("设备不可用"), 0}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			r := &delayedRecorder{opened: make(chan struct{}), finish: make(chan struct{}), err: tc.err}
			h.core.recorder = r
			started := make(chan error, 1)
			go func() { started <- h.core.StartRecording(SourceWindow) }()
			<-r.opened
			h.core.dict.mu.Lock()
			detached := h.core.dict.rec.done
			h.core.dict.mu.Unlock()
			go func() {
				<-detached
				close(r.finish)
			}()
			h.core.CancelDictation()
			<-started
			if got := r.stops.Load(); got != tc.stops {
				t.Fatalf("设备关闭了 %d 次，预期 %d 次", got, tc.stops)
			}
			st := h.core.Dictation()
			if st.State != "idle" || st.Last == nil || st.Last.Message != "已取消" || h.up.count() != 0 {
				t.Fatalf("取消后状态异常：%+v", st)
			}
		})
	}
}

func (f *fakeRecorder) lastDevice() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.device
}

func (f *fakeRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

func (f *fakeRecorder) set(fn func(f *fakeRecorder)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeRecorder) lastSent() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.sent...)
}

// fakeTools 是假的剪贴板 / 粘贴工具：记下调用，按 missing / failing 假装没装 / 失败。
type fakeTools struct {
	mu      sync.Mutex
	calls   []string // "wl-copy:文字"、"wtype"
	missing map[string]bool
	failing map[string]bool
}

func (f *fakeTools) output(wayland bool) *Output {
	return &Output{
		Wayland: wayland,
		LookPath: func(name string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.missing[name] {
				return "", errors.New("not found")
			}
			return "/fake/" + name, nil
		},
		Run: func(ctx context.Context, name string, args []string, stdin string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failing[name] {
				return errors.New("exit status 2：failed to connect socket")
			}
			c := name
			if stdin != "" {
				c += ":" + stdin
			}
			f.calls = append(f.calls, c)
			return nil
		},
	}
}

func (f *fakeTools) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func (f *fakeTools) set(fn func(f *fakeTools)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

// upstream 是本地假的百炼原生识别接口。
type upstream struct {
	mu      sync.Mutex
	reply   func(w http.ResponseWriter) // 缺省回 text
	text    string
	calls   int
	lastWAV []byte
	block   chan struct{} // 非空时请求等它关闭（或请求被取消）
}

func (u *upstream) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != asrPath || r.Header.Get("Authorization") != "Bearer sk-test-123" {
			t.Errorf("请求不对：%s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body struct {
			Input struct {
				Messages []struct {
					Content []struct {
						InputAudio struct {
							Data string `json:"data"`
						} `json:"input_audio"`
					} `json:"content"`
				} `json:"messages"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var wav []byte
		if len(body.Input.Messages) == 1 && len(body.Input.Messages[0].Content) > 0 {
			s := body.Input.Messages[0].Content[0].InputAudio.Data
			wav, _ = base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "data:audio/wav;base64,"))
		}
		u.mu.Lock()
		u.calls++
		u.lastWAV = wav
		reply, text, block := u.reply, u.text, u.block
		u.mu.Unlock()
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		if reply != nil {
			reply(w)
			return
		}
		b, _ := json.Marshal(map[string]any{"output": map[string]string{"text": text}, "request_id": "r"})
		w.Write(b)
	})
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *upstream) set(fn func(u *upstream)) {
	u.mu.Lock()
	fn(u)
	u.mu.Unlock()
}

type harness struct {
	t        *testing.T
	core     *Core
	rec      *fakeRecorder
	tools    *fakeTools
	up       *upstream
	dir      string
	mu       sync.Mutex
	notes    []string
	profile  string
	channel  string
	events   chan DictationStatus
	historyN int
}

func noPortal(t *testing.T) {
	old := openPortal
	openPortal = func(shortcuts.Options) (*shortcuts.Portal, error) {
		return nil, shortcuts.ErrUnsupported
	}
	t.Cleanup(func() { openPortal = old })
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Setenv("DASHSCOPE_API_KEY", "") // 不让开发机上的环境变量混进来
	dir := t.TempDir()
	h := &harness{t: t, rec: &fakeRecorder{tone: true}, tools: &fakeTools{}, up: &upstream{text: "你好，世界。"}, dir: dir, events: make(chan DictationStatus, 1024)}
	srv := httptest.NewServer(h.up.handler(t))
	t.Cleanup(srv.Close)
	c, err := New(Options{
		Shell: "test", Exec: []string{"/x/vox"},
		ConfigDir: filepath.Join(dir, "config"), AutostartDir: filepath.Join(dir, "autostart"), HistoryPath: filepath.Join(dir, "data", "history.jsonl"),
		Recorder: h.rec, Output: h.tools.output(true),
		Notify: func(summary, body string) {
			h.mu.Lock()
			h.notes = append(h.notes, body)
			h.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.OnEvent(func(name string, data any) {
		if st, ok := data.(DictationStatus); ok {
			select {
			case h.events <- st:
			default:
			}
		}
	})
	c.Start()
	t.Cleanup(c.Close)
	h.core = c

	// 和用户在界面里做的一样：新建渠道（自定义地址指向假服务）、填密钥、选识别模型。
	res := h.call("saveChannel", map[string]any{"channel": map[string]any{
		"name": "本机百炼", "driver": "dashscope", "endpoint": srv.URL,
		"models": []map[string]string{{"id": "qwen-audio-3.1-asr-flash"}, {"id": "qwen-plus"}},
	}})
	h.channel = res.(map[string]any)["id"].(string)
	h.profile = h.channel + "/qwen-audio-3.1-asr-flash"
	h.call("setKey", map[string]string{"id": h.channel, "key": "sk-test-123"})
	h.call("updateSettings", map[string]any{"model": h.profile})
	return h
}

func (h *harness) call(method string, params any) any {
	h.t.Helper()
	b, _ := json.Marshal(params)
	res, err := h.core.Call(method, b)
	if err != nil {
		h.t.Fatalf("%s：%v", method, err)
	}
	return res
}

func (h *harness) callErr(method string, params any) error {
	h.t.Helper()
	b, _ := json.Marshal(params)
	_, err := h.core.Call(method, b)
	return err
}

// say 按住 hold 时长再松开，等这一段出结果。
func (h *harness) say(source string, hold time.Duration) DictationResult {
	h.t.Helper()
	before := h.core.Dictation().Last
	if err := h.core.StartRecording(source); err != nil {
		h.t.Fatalf("开始录音：%v", err)
	}
	time.Sleep(hold)
	h.core.StopRecording()
	return h.waitResult(before)
}

func (h *harness) waitResult(before *DictationResult) DictationResult {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := h.core.Dictation()
		if st.Last != nil && st.Last != before && st.State == "idle" {
			return *st.Last
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("等不到结果：%+v", h.core.Dictation())
	return DictationResult{}
}

func (h *harness) history() HistoryPage {
	return h.core.history.List("", 0)
}

func (h *harness) notifications() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.notes...)
}

// 完整流程：录音原样到上游、文字去标点后粘贴、记进历史；设置改了下一段立刻按新的来。
func TestDictationFlow(t *testing.T) {
	noPortal(t)
	h := newHarness(t)

	var mine []TranscribeModel
	for _, m := range h.core.State().Models {
		if strings.HasPrefix(m.Profile, h.channel+"/") {
			mine = append(mine, m)
		} else if m.Unavailable != "未填写密钥" {
			t.Errorf("内置渠道没填密钥，应当列出并说明：%+v", m)
		}
	}
	if len(mine) != 1 || mine[0].Profile != h.profile || mine[0].Unavailable != "" || mine[0].Rate != 16000 {
		t.Fatalf("识别模型列表不对（qwen-plus 不是识别模型，不该列）：%+v", mine)
	}

	r := h.say(SourceHotkey, 600*time.Millisecond)
	if !r.OK || r.Text != "你好 世界" || r.Message != "已粘贴（ydotool）" {
		t.Fatalf("结果：%+v", r)
	}
	if got := h.tools.take(); len(got) != 2 || got[0] != "wl-copy:你好 世界" || got[1] != "ydotool" {
		t.Fatalf("应先写剪贴板再按粘贴：%v", got)
	}
	h.up.mu.Lock()
	wav := h.up.lastWAV
	h.up.mu.Unlock()
	pcm, err := transcribe.PCMFromWAV(wav, 16000)
	if err != nil || len(pcm) == 0 || !bytes.Equal(pcm, cleanPCM(h.rec.lastSent(), 16000)) {
		t.Fatalf("上游收到的应当是整理过一次的录音：%d / %d 字节 %v", len(pcm), len(h.rec.lastSent()), err)
	}
	hist := h.history()
	if hist.All != 1 || hist.Entries[0].Text != "你好 世界" || hist.Entries[0].Delivery != "已粘贴（ydotool）" ||
		hist.Entries[0].Model != "本机百炼 / qwen-audio-3.1-asr-flash" || hist.Entries[0].DurationMs < 500 || r.EntryID != hist.Entries[0].ID {
		t.Fatalf("历史：%+v", hist)
	}
	if fi, err := os.Stat(hist.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("历史文件权限：%v %v", fi.Mode(), err)
	}

	// 设置立即生效：保留标点、只复制到剪贴板。
	h.call("updateSettings", map[string]any{"stripPunctuation": false, "output": "clipboard"})
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if r.Text != "你好，世界。" || r.Message != "已复制到剪贴板" {
		t.Fatalf("改设置后：%+v", r)
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好，世界。" {
		t.Fatalf("只复制：%v", got)
	}
	// 只记历史：不碰剪贴板。
	h.call("updateSettings", map[string]any{"output": "history"})
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if r.Message != "只记进历史" || len(h.tools.take()) != 0 || h.history().All != 3 {
		t.Fatalf("只记历史：%+v", r)
	}
	// 设置重启后还在（新 Core 读同一个目录）。
	st2, err := newSettingsStore(filepath.Join(h.dir, "config")).get()
	if err != nil || st2.Output != OutputHistory || st2.StripPunctuation || st2.Model != h.profile {
		t.Fatalf("设置没存下来：%+v %v", st2, err)
	}

	// 从窗口按钮开始的录音不自动粘贴（焦点在 Vox 自己身上）。
	h.call("updateSettings", map[string]any{"output": "paste", "stripPunctuation": true, "sentenceBreak": true})
	r = h.say(SourceWindow, 400*time.Millisecond)
	if r.Text != "你好 世界" || !strings.HasPrefix(r.Message, "已复制到剪贴板（从 Vox 窗口里开始") {
		t.Fatalf("窗口录音：%+v", r)
	}
	if got := h.tools.take(); len(got) != 1 {
		t.Fatalf("窗口录音只该复制：%v", got)
	}

	// 历史：查、复制、删、清空。
	if p := h.core.history.List("，", 0); p.Total != 2 || p.All != 4 {
		t.Fatalf("搜索：%+v", p)
	}
	id := h.history().Entries[0].ID
	h.call("copyHistory", map[string]string{"id": id})
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("复制历史：%v", got)
	}
	h.call("deleteHistory", map[string]string{"id": id})
	if h.history().All != 3 || h.callErr("deleteHistory", map[string]string{"id": id}) == nil {
		t.Fatal("删除历史")
	}
	h.call("clearHistory", nil)
	if h.history().All != 0 {
		t.Fatal("清空历史")
	}

	// 关掉「自动调音量、裁静音」：送出的和录下的逐字节一样。
	h.call("updateSettings", map[string]bool{"cleanAudio": false})
	h.say(SourceHotkey, 400*time.Millisecond)
	h.up.mu.Lock()
	wav = h.up.lastWAV
	h.up.mu.Unlock()
	if pcm, err := transcribe.PCMFromWAV(wav, 16000); err != nil || !bytes.Equal(pcm, h.rec.lastSent()) {
		t.Fatalf("关掉整理后上游收到的录音和录下的不一样：%v", err)
	}
	if n := len(h.notifications()); n != 0 {
		t.Fatalf("成功时不该发通知：%d", n)
	}
}

// 粘贴工具缺失、剪贴板写不进：不假装成功，文字照样进历史。
func TestDictationDeliveryProblems(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.tools.set(func(f *fakeTools) {
		f.failing = map[string]bool{"ydotool": true}
		f.missing = map[string]bool{"wtype": true}
	})
	r := h.say(SourceHotkey, 400*time.Millisecond)
	if !r.OK || !r.Warning || !strings.Contains(r.Message, "没能自动粘贴") || !strings.Contains(r.Message, "Ctrl+V") {
		t.Fatalf("粘贴失败：%+v", r)
	}
	if n := h.notifications(); len(n) != 1 {
		t.Fatalf("窗口关着时没完全做到也要通知：%v", n)
	}
	h.tools.set(func(f *fakeTools) { f.missing = map[string]bool{"wl-copy": true} })
	if hint := h.core.State().Output.Hint; !strings.Contains(hint, "wl-clipboard") {
		t.Fatalf("缺剪贴板工具的提示：%q", hint)
	}
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if !r.Warning || !strings.Contains(r.Message, "没能送出") || r.Text != "你好 世界" {
		t.Fatalf("剪贴板写不进：%+v", r)
	}
	hist := h.history()
	if hist.All != 2 || !strings.HasPrefix(hist.Entries[0].Delivery, "没送出") || hist.Entries[0].Text != "你好 世界" {
		t.Fatalf("历史：%+v", hist.Entries)
	}
}

// 各种失败都如实报出来，窗口关着时发通知；窗口开着时不发（界面上看得到）。
func TestDictationErrors(t *testing.T) {
	noPortal(t)
	h := newHarness(t)

	// 上游不认密钥：记进历史、提示换密钥。
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) {
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"r"}`)
		}
	})
	r := h.say(SourceHotkey, 400*time.Millisecond)
	if r.OK || !strings.Contains(r.Message, "不认这把密钥") || !strings.Contains(r.Message, "InvalidApiKey") {
		t.Fatalf("401：%+v", r)
	}
	if hist := h.history(); hist.All != 1 || hist.Entries[0].Error == "" || hist.Entries[0].Text != "" {
		t.Fatalf("失败也记历史：%+v", hist)
	}
	if n := h.notifications(); len(n) != 1 || !strings.Contains(n[0], "密钥") {
		t.Fatalf("通知：%v", n)
	}
	h.up.set(func(u *upstream) { u.reply = nil })

	// 窗口开着：不发通知。
	h.call("windowOpen", map[string]bool{"open": true})
	h.rec.set(func(f *fakeRecorder) { f.tone = false })
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if r.OK || !strings.Contains(r.Message, "没有录到声音") {
		t.Fatalf("静音：%+v", r)
	}
	if len(h.notifications()) != 1 {
		t.Fatal("窗口开着时不该发通知")
	}
	h.rec.set(func(f *fakeRecorder) { f.tone = true })
	calls := h.up.count()

	// 太短：当误触，不识别。
	r = h.say(SourceHotkey, 50*time.Millisecond)
	if !r.OK || !strings.Contains(r.Message, "太短") {
		t.Fatalf("误触：%+v", r)
	}
	// 设备打不开 / 录音中断。
	h.rec.set(func(f *fakeRecorder) {
		f.err = errors.New("没有连上音频服务（PipeWire / PulseAudio），没法录音：connection refused")
	})
	if err := h.core.StartRecording(SourceHotkey); err == nil || h.core.Dictation().State != "idle" || !strings.Contains(h.core.Dictation().Last.Message, "音频服务") {
		t.Fatalf("设备打不开：%v %+v", err, h.core.Dictation())
	}
	h.rec.set(func(f *fakeRecorder) { f.err = nil; f.health = errors.New("audio: sound server disconnected") })
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if r.OK || !strings.Contains(r.Message, "录音中断") {
		t.Fatalf("录音中断：%+v", r)
	}
	h.rec.set(func(f *fakeRecorder) { f.health = nil })
	if h.up.count() != calls {
		t.Fatal("这些情况都不该调上游")
	}

	// 清掉密钥：模型变成「未填写密钥」，开始录音前就报出来，不去录。
	h.call("clearKey", map[string]string{"id": h.channel})
	st := h.core.State()
	for _, m := range st.Models {
		if m.Profile == h.profile && m.Unavailable != "未填写密钥" {
			t.Fatalf("清掉密钥后：%+v", m)
		}
	}
	if st.Channels.List[len(st.Channels.List)-1].Key {
		t.Fatal("清掉密钥后还显示有密钥")
	}
	opened := h.rec.count()
	if err := h.core.StartRecording(SourceHotkey); err == nil || !strings.Contains(err.Error(), "未填写密钥") || h.rec.count() != opened {
		t.Fatalf("没密钥：%v", err)
	}
	// 没选模型 / 模型所在渠道被删。
	h.call("setKey", map[string]string{"id": h.channel, "key": "sk-test-123"})
	h.call("deleteChannel", map[string]string{"id": h.channel})
	if err := h.core.StartRecording(SourceHotkey); err == nil || !strings.Contains(err.Error(), "已经不在了") {
		t.Fatalf("模型被删：%v", err)
	}
	h.call("updateSettings", map[string]string{"model": ""})
	if err := h.core.StartRecording(SourceHotkey); err == nil || !strings.Contains(err.Error(), "还没有选") {
		t.Fatalf("没选模型：%v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(h.dir, "config", "app-keys.json")); strings.Contains(string(b), h.channel) {
		t.Fatalf("删渠道要连密钥一起删：%s", b)
	}
}

// 连续触发：识别中可以接着说，结果按先后送出；取消会丢掉正在识别和排队的段。
func TestDictationQueueAndCancel(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	block := make(chan struct{})
	h.up.set(func(u *upstream) { u.block = block })

	if err := h.core.StartRecording(SourceHotkey); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.State == "transcribing" && s.Pending == 1 })
	// 识别还卡着，说第二段。
	h.core.StartRecording(SourceHotkey)
	if s := h.core.Dictation(); s.State != "recording" || s.Pending != 1 {
		t.Fatalf("识别中开始录第二段：%+v", s)
	}
	time.Sleep(400 * time.Millisecond)
	// 热键再按一次 = 结束（桌面不发松开时的兜底）。
	h.core.StartRecording(SourceHotkey)
	waitState(t, h, func(s DictationStatus) bool { return s.State == "transcribing" && s.Pending == 2 })

	// 取消：两段都不要了，不记历史、不送出。
	h.core.CancelDictation()
	waitState(t, h, func(s DictationStatus) bool { return s.State == "idle" && s.Pending == 0 })
	if l := h.core.Dictation().Last; l == nil || l.Message != "已取消" {
		t.Fatalf("取消：%+v", l)
	}
	close(block)
	h.up.set(func(u *upstream) { u.block = nil })
	time.Sleep(200 * time.Millisecond)
	if h.history().All != 0 || len(h.tools.take()) != 0 {
		t.Fatal("取消的段不该送出或记历史")
	}

	// 取消正在录的：不识别。
	h.core.StartRecording(SourceHotkey)
	time.Sleep(300 * time.Millisecond)
	calls := h.up.count()
	h.core.CancelDictation()
	if s := h.core.Dictation(); s.State != "idle" || h.up.count() != calls {
		t.Fatalf("取消录音：%+v", s)
	}

	// 两段排队：按顺序出结果。
	texts := []string{"第一段", "第二段"}
	var n int
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) {
			time.Sleep(150 * time.Millisecond)
			b, _ := json.Marshal(map[string]any{"output": map[string]string{"text": texts[n]}})
			n++
			w.Write(b)
		}
	})
	for range 2 {
		h.core.StartRecording(SourceHotkey)
		time.Sleep(350 * time.Millisecond)
		h.core.StopRecording()
	}
	waitState(t, h, func(s DictationStatus) bool { return s.State == "idle" && s.Pending == 0 && h.history().All == 2 })
	hist := h.history().Entries
	if hist[1].Text != "第一段" || hist[0].Text != "第二段" {
		t.Fatalf("顺序：%+v", hist)
	}
	if got := h.tools.take(); len(got) != 4 || got[0] != "wl-copy:第一段" || got[2] != "wl-copy:第二段" {
		t.Fatalf("送出顺序：%v", got)
	}
	// 录音中有电平事件。
	sawLevel := false
	for len(h.events) > 0 {
		if s := <-h.events; s.State == "recording" && s.Level > 0.1 {
			sawLevel = true
		}
	}
	if !sawLevel {
		t.Fatal("录音时应推送输入电平")
	}
}

func waitState(t *testing.T, h *harness, ok func(DictationStatus) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok(h.core.Dictation()) {
			return
		}
	}
	t.Fatalf("状态不对：%+v", h.core.Dictation())
}

// 退出时正在识别的段被取消，不留协程、不记历史。
func TestDictationClose(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.up.set(func(u *upstream) { u.block = make(chan struct{}) })
	h.core.StartRecording(SourceHotkey)
	time.Sleep(350 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.State == "transcribing" })
	done := make(chan struct{})
	go func() { h.core.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 卡住了")
	}
	if h.history().All != 0 {
		t.Fatal("退出时取消的段不该记历史")
	}
	if err := h.core.StartRecording(SourceHotkey); err != nil || h.core.Dictation().State != "idle" {
		t.Fatal("退出后不该再开始录音")
	}
}

func TestCancelDuringDelivery(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	copyStarted := make(chan struct{})
	h.core.output.Run = func(ctx context.Context, name string, args []string, stdin string) error {
		if name != "wl-copy" {
			t.Errorf("取消后不应继续尝试粘贴，调用了 %s", name)
			return nil
		}
		close(copyStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	if err := h.core.StartRecording(SourceHotkey); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	h.core.StopRecording()
	select {
	case <-copyStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("未开始复制")
	}
	h.core.CancelDictation()
	waitState(t, h, func(s DictationStatus) bool { return s.Pending == 0 })
	if s := h.core.Dictation(); s.Last == nil || s.Last.Message != "已取消" || h.history().All != 0 {
		t.Fatalf("取消后不能再交付文字或记历史：%+v，历史 %d 条", s.Last, h.history().All)
	}
}

func TestClearKeptWhileTranscribing(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.call("updateSettings", map[string]bool{"keepAudio": true})
	block := make(chan struct{})
	h.up.set(func(u *upstream) {
		u.block = block
		u.reply = func(w http.ResponseWriter) { w.WriteHeader(401) }
	})
	if err := h.core.StartRecording(SourceWindow); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.Pending == 1 && h.up.count() == 1 })
	retryErr := h.callErr("retry", nil)
	h.call("clearKeptAudio", nil)
	close(block)
	r := h.waitResult(nil)
	if retryErr == nil || h.up.count() != 1 {
		t.Errorf("正在识别的录音被重复提交，调用 %d 次", h.up.count())
	}
	if r.OK || strings.Contains(r.Message, "录音已保留") || h.core.State().KeptAudio != nil {
		t.Errorf("清除后不应继续提示保留录音：%+v", r)
	}
}

// 选麦克风：列出设备、按设置录选中的那个；选的设备不在了如实报错，不悄悄改录系统默认设备。
func TestMicrophoneChoice(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	if m := h.call("microphones", nil).(Microphones); m.Error == "" || len(m.List) != 0 {
		t.Fatalf("音频服务没连上时要说原因：%+v", m)
	}
	h.rec.set(func(f *fakeRecorder) {
		f.mics = []audio.Device{{ID: "builtin", Name: "内置麦克风", Default: true}, {ID: "usb", Name: "USB 麦克风"}}
	})
	if m := h.call("microphones", nil).(Microphones); m.Error != "" || len(m.List) != 2 || m.List[1].Name != "USB 麦克风" {
		t.Fatalf("设备列表：%+v", m)
	}
	if err := h.callErr("microphones", map[string]any{"x": 1}); err == nil {
		t.Fatal("多余参数应当报错")
	}
	h.call("updateSettings", map[string]string{"microphone": "usb"})
	if r := h.say(SourceHotkey, 400*time.Millisecond); !r.OK || h.rec.lastDevice() != "usb" {
		t.Fatalf("录选中的设备：%+v %q", r, h.rec.lastDevice())
	}
	// 设备拔掉了：开始录音就报出来，不调上游。
	h.rec.set(func(f *fakeRecorder) { f.mics = f.mics[:1] })
	calls := h.up.count()
	if err := h.core.StartRecording(SourceHotkey); !errors.Is(err, ErrMicrophoneGone) || h.core.Dictation().State != "idle" {
		t.Fatalf("设备不在：%v %+v", err, h.core.Dictation())
	}
	if l := h.core.Dictation().Last; l == nil || !strings.Contains(l.Message, "系统默认") || h.up.count() != calls {
		t.Fatalf("要提示换设备：%+v", l)
	}
	// 没录到声音时说清楚录的是哪个设备。
	h.call("updateSettings", map[string]string{"microphone": ""})
	h.rec.set(func(f *fakeRecorder) { f.tone = false })
	if r := h.say(SourceHotkey, 400*time.Millisecond); r.OK || !strings.Contains(r.Message, "系统默认输入设备") || h.rec.lastDevice() != "" {
		t.Fatalf("静音：%+v", r)
	}
	st, err := newSettingsStore(filepath.Join(h.dir, "config")).get()
	if err != nil || st.Microphone != "" || st.HotkeyMode != HotkeyHold {
		t.Fatalf("设置：%+v %v", st, err)
	}
	if err := h.callErr("updateSettings", map[string]string{"hotkeyMode": "double"}); err == nil {
		t.Fatal("不认识的热键用法应当报错")
	}
}

// 托盘开始的录音：照设置粘贴（焦点还在用户的窗口上）；托盘里再点开始不会另起一段。
func TestTrayRecording(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	before := h.core.Dictation().Last
	if _, err := h.core.Call("record", json.RawMessage(`{"action":"start","source":"tray"}`)); err != nil {
		t.Fatal(err)
	}
	if s := h.core.Dictation(); s.State != "recording" || s.Source != SourceTray || !strings.Contains(s.Tooltip, "托盘") {
		t.Fatalf("托盘开始：%+v", s)
	}
	h.core.Call("record", json.RawMessage(`{"action":"start","source":"tray"}`))
	time.Sleep(400 * time.Millisecond)
	h.core.Call("record", json.RawMessage(`{"action":"stop","source":"tray"}`))
	r := h.waitResult(before)
	if r.Message != "已粘贴（ydotool）" || h.rec.count() != 1 {
		t.Fatalf("托盘录音：%+v（打开设备 %d 次）", r, h.rec.count())
	}
	if _, err := h.core.Call("record", json.RawMessage(`{"action":"start","source":"hotkey"}`)); err == nil {
		t.Fatal("界面不能冒充热键来源")
	}
}

// 历史条数上限：多出来的旧记录删掉，读不懂的行不算条数、原样留在原处；调小上限时立刻生效。
func TestHistoryLimit(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	h.call("updateSettings", map[string]string{"output": "history"})
	for range 3 {
		h.say(SourceHotkey, 350*time.Millisecond)
	}
	f, _ := os.OpenFile(h.history().Path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{坏掉的行\n")
	f.Close()
	for range 9 {
		if _, err := h.core.history.Append(HistoryEntry{Text: "旧"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.callErr("updateSettings", map[string]int{"historyLimit": 5}); err == nil {
		t.Fatal("上限太小应当报错")
	}
	h.call("updateSettings", map[string]int{"historyLimit": 10})
	if p := h.history(); p.All != 10 || p.Broken != 1 {
		t.Fatalf("调小上限后：%d 条，%d 行读不懂", p.All, p.Broken)
	}
	h.say(SourceHotkey, 350*time.Millisecond)
	p := h.history()
	if p.All != 10 || p.Broken != 1 || p.Entries[0].Text != "你好 世界" {
		t.Fatalf("新记一条后：%+v", p)
	}
	b, _ := os.ReadFile(p.Path)
	if !strings.Contains(string(b), "{坏掉的行") {
		t.Fatal("读不懂的行被删了")
	}
	h.call("updateSettings", map[string]int{"historyLimit": 0})
	for range 3 {
		h.core.history.Append(HistoryEntry{Text: "不限"})
	}
	if p := h.history(); p.All != 13 {
		t.Fatalf("不限：%d", p.All)
	}
}

// 保留录音：缺省不留；打开后只留最近一段（私有目录 0700、文件 0600），失败后换设置重新识别，
// 重新识别不自动粘贴、不重复排队；关掉或清除立刻删掉，之前开始的录音也不会再写回来。
func TestKeptAudioRetry(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	kept := filepath.Join(h.dir, "data", "kept-audio", "last-recording.wav")
	h.say(SourceHotkey, 350*time.Millisecond)
	if _, err := os.Stat(kept); !os.IsNotExist(err) || h.core.State().KeptAudio != nil {
		t.Fatal("缺省不该保留录音")
	}
	if err := h.callErr("retry", nil); err == nil || !strings.Contains(err.Error(), "保留最近一段录音") {
		t.Fatalf("没打开时重新识别：%v", err)
	}

	h.call("updateSettings", map[string]bool{"keepAudio": true})
	h.up.set(func(u *upstream) {
		u.reply = func(w http.ResponseWriter) {
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"InvalidApiKey","message":"bad"}`)
		}
	})
	r := h.say(SourceHotkey, 450*time.Millisecond)
	h.up.mu.Lock()
	firstWAV := h.up.lastWAV
	h.up.mu.Unlock()
	if r.OK || !strings.Contains(r.Message, "重新识别上一段") {
		t.Fatalf("失败时提示可以重新识别：%+v", r)
	}
	fi, err := os.Stat(kept)
	di, derr := os.Stat(filepath.Dir(kept))
	if err != nil || fi.Mode().Perm() != 0o600 || derr != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("保留的录音：%v %v %v", fi, err, derr)
	}
	wav, _ := os.ReadFile(kept)
	pcm, err := transcribe.PCMFromWAV(wav, 16000)
	if err != nil || !bytes.Equal(pcm, h.rec.lastSent()) {
		t.Fatalf("保留的录音和录下的不一样：%v", err)
	}
	if ka := h.core.State().KeptAudio; ka == nil || ka.DurationMs < 400 {
		t.Fatalf("状态：%+v", ka)
	}

	// 换好密钥后重新识别：上游收到同一段录音，结果只复制不粘贴，历史里标明是重新识别。
	h.up.set(func(u *upstream) { u.reply = nil })
	h.tools.take()
	before := h.core.Dictation().Last
	h.call("retry", nil)
	r = h.waitResult(before)
	if !r.OK || r.Text != "你好 世界" || !strings.Contains(r.Message, "已复制到剪贴板") || !strings.Contains(r.Message, "不自动粘贴") {
		t.Fatalf("重新识别：%+v", r)
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("重新识别只该复制：%v", got)
	}
	// 保留的是原始录音；重新识别按设置整理一次，和第一次送出的一样（没有叠加两次增益）。
	h.up.mu.Lock()
	same := bytes.Equal(h.up.lastWAV, firstWAV) && !bytes.Equal(h.up.lastWAV, wav)
	h.up.mu.Unlock()
	if !same {
		t.Fatal("重新识别送的应当和第一次送的一样（保留的那段只整理一次）")
	}
	if e := h.history().Entries[0]; !e.Retry || !strings.HasPrefix(e.Delivery, "重新识别") || e.Text != "你好 世界" {
		t.Fatalf("历史：%+v", e)
	}

	// 连点两下：只排一段。
	block := make(chan struct{})
	h.up.set(func(u *upstream) { u.block = block })
	calls := h.up.count()
	h.call("retry", nil)
	if err := h.callErr("retry", nil); err == nil || !strings.Contains(err.Error(), "还没完成") {
		t.Fatalf("重复重新识别：%v", err)
	}
	close(block)
	h.up.set(func(u *upstream) { u.block = nil })
	waitState(t, h, func(s DictationStatus) bool { return s.State == "idle" && s.Pending == 0 })
	if h.up.count() != calls+1 {
		t.Fatalf("应当只识别一次：%d", h.up.count()-calls)
	}

	// 录音中关掉开关 / 清除 / 取消：这段都不会写回来。
	for _, act := range []func(){
		func() {
			h.call("updateSettings", map[string]bool{"keepAudio": false})
			h.call("updateSettings", map[string]bool{"keepAudio": true})
		},
		func() { h.call("clearKeptAudio", nil) },
	} {
		h.call("clearKeptAudio", nil)
		before := h.core.Dictation().Last
		h.core.StartRecording(SourceHotkey)
		time.Sleep(350 * time.Millisecond)
		act()
		h.core.StopRecording()
		h.waitResult(before)
		if _, err := os.Stat(kept); !os.IsNotExist(err) {
			t.Fatal("清除之后，之前开始的录音不该写回来")
		}
	}
	h.core.StartRecording(SourceHotkey)
	time.Sleep(350 * time.Millisecond)
	h.core.CancelDictation()
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatal("取消的录音不该保留")
	}
	// 关掉开关：立刻删掉。
	h.say(SourceHotkey, 350*time.Millisecond)
	if _, err := os.Stat(kept); err != nil {
		t.Fatal("打开时应当保留")
	}
	h.call("updateSettings", map[string]bool{"keepAudio": false})
	if _, err := os.Stat(kept); !os.IsNotExist(err) || h.core.State().KeptAudio != nil {
		t.Fatal("关掉后应当删掉")
	}
}
