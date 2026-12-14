package desktop

// 边说边出字的用户流程测试：假录音 → 真底座库（transcribe.Stream、engine、dashscope driver 的 realtime 接口）
// → 本地假的百炼实时识别服务（WebSocket，事件形状照文档「Qwen-ASR-Realtime 客户端 / 服务端事件」，和 driver 单测里的一样）。
// 只证明 Vox 这一侧的逻辑：预览和结果分开、只送一次、失败改整段、取消和退出时连接收干净；没有连过真的实时识别服务。

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeRealtime 是本地假的 qwen3-asr-flash-realtime。每收到一段音频就把「这句话」的预览往后多出一个字，
// session.finish 时定稿（transcript）再 session.finished。
type fakeRealtime struct {
	t      *testing.T
	active atomic.Int32 // 还开着的连接
	total  atomic.Int32 // 一共连过几次

	mu        sync.Mutex
	audio     []int         // 每个连接收到的音频字节数
	finals    []string      // 依次用作每个连接的定稿文字（用完了就用最后一个）
	breakConn map[int]bool  // 第几个连接（从 0 数）收到两段音频后直接断开（模拟断网）
	noFinal   map[int]bool  // 只给预览，没给定稿就正常结束
	itemDeny  bool          // 在单句的 failed 事件里拒绝
	deny      bool          // 一连上就报 InvalidApiKey
	block     chan struct{} // 非空时 session.finish 之后等它关闭再定稿
}

const realtimeText = "你好，世界。"

func (f *fakeRealtime) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api-ws/v1/realtime" || r.URL.Query().Get("model") != "qwen3-asr-flash-realtime" || r.Header.Get("Authorization") != "Bearer sk-test-123" {
		f.t.Errorf("实时识别请求不对：%s %q", r.URL, r.Header.Get("Authorization"))
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	f.active.Add(1)
	defer f.active.Add(-1)
	f.mu.Lock()
	n := int(f.total.Add(1)) - 1
	f.audio = append(f.audio, 0)
	final := realtimeText
	if len(f.finals) > 0 {
		final = f.finals[min(n, len(f.finals)-1)]
	}
	deny, brk, block := f.deny, f.breakConn[n], f.block
	noFinal, itemDeny := f.noFinal[n], f.itemDeny
	f.mu.Unlock()
	ctx := r.Context()
	send := func(v map[string]any) error {
		b, _ := json.Marshal(v)
		return conn.Write(ctx, websocket.MessageText, b)
	}
	if deny {
		send(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "code": "InvalidApiKey", "message": "Invalid API-key provided."}})
		return
	}
	send(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess"}})
	appends := 0
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return // 对方关了连接（取消、退出）
		}
		var ev struct {
			Type  string `json:"type"`
			Audio string `json:"audio"`
		}
		json.Unmarshal(data, &ev)
		switch ev.Type {
		case "session.update":
			send(map[string]any{"type": "session.updated", "session": map[string]any{}})
		case "input_audio_buffer.append":
			pcm, _ := base64.StdEncoding.DecodeString(ev.Audio)
			f.mu.Lock()
			f.audio[n] += len(pcm)
			f.mu.Unlock()
			appends++
			if brk && appends == 2 {
				return // 断网
			}
			rs := []rune(final)
			k := min(appends, len(rs))
			send(map[string]any{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_1", "text": string(rs[:k/2]), "stash": string(rs[k/2 : k])})
		case "session.finish":
			if block != nil {
				// 之后不再有客户端事件：CloseRead 的 ctx 在对方关掉连接时结束，用它看出 Vox 有没有把连接收掉。
				closed := conn.CloseRead(ctx)
				select {
				case <-block:
				case <-closed.Done():
					return
				}
			}
			if itemDeny {
				send(map[string]any{"type": "conversation.item.input_audio_transcription.failed", "item_id": "item_1",
					"error": map[string]string{"code": "InvalidApiKey", "message": "Invalid API-key provided."}})
			} else if !noFinal {
				send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_1", "transcript": final})
			}
			send(map[string]any{"type": "session.finished"})
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

func (f *fakeRealtime) set(fn func(f *fakeRealtime)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeRealtime) audioOf(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audio[n]
}

// waitIdle 等所有连接都关掉（资源收干净）。
func (f *fakeRealtime) waitIdle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f.active.Load() == 0 {
			return
		}
	}
	t.Fatalf("还有 %d 个实时识别连接没关", f.active.Load())
}

// realtimeHarness 在 harness 上加一个指向假实时识别服务的渠道，并选它的 qwen3-asr-flash-realtime。
func realtimeHarness(t *testing.T) (*harness, *fakeRealtime) {
	h := newHarness(t)
	f := &fakeRealtime{t: t}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	res := h.call("saveChannel", map[string]any{"channel": map[string]any{
		"name": "实时百炼", "driver": "dashscope", "endpoint": srv.URL,
		"models": []map[string]string{{"id": "qwen3-asr-flash-realtime"}},
	}})
	id := res.(map[string]any)["id"].(string)
	h.call("setKey", map[string]string{"id": id, "key": "sk-test-123"})
	profile := id + "/qwen3-asr-flash-realtime"
	found := false
	for _, m := range h.core.State().Models {
		if m.Profile == profile {
			found = m.Realtime
		} else if m.Profile == h.profile && m.Realtime {
			t.Fatal("整段识别模型不该标成能边说边出字")
		}
	}
	if !found {
		t.Fatal("实时识别模型应当标成能边说边出字")
	}
	h.call("updateSettings", map[string]string{"model": profile})
	return h, f
}

// 边说边出字：录音中有预览（托盘提示里也有），预览不送出；松开后只送一次定稿全文；录音一个字节不差到了上游；连接收干净。
func TestRealtimeDictation(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)
	before := h.core.Dictation().Last
	if err := h.core.StartRecording(SourceHotkey); err != nil {
		t.Fatal(err)
	}
	waitState(t, h, func(s DictationStatus) bool {
		return s.State == "recording" && s.Live && len([]rune(s.Preview)) >= 2 && strings.Contains(s.Tooltip, s.Preview)
	})
	if got := h.tools.take(); len(got) != 0 {
		t.Fatalf("预览不该送出：%v", got)
	}
	time.Sleep(300 * time.Millisecond)
	h.core.StopRecording()
	r := h.waitResult(before)
	if !r.OK || r.Text != "你好 世界" || r.Message != "已粘贴（ydotool）" {
		t.Fatalf("结果：%+v", r)
	}
	if got := h.tools.take(); len(got) != 2 || got[0] != "wl-copy:你好 世界" || got[1] != "ydotool" {
		t.Fatalf("应当只送一次：%v", got)
	}
	if s := h.core.Dictation(); s.Preview != "" || s.Live {
		t.Fatalf("出结果后预览要清掉：%+v", s)
	}
	hist := h.history()
	if hist.All != 1 || !hist.Entries[0].Realtime || hist.Entries[0].Text != "你好 世界" {
		t.Fatalf("历史：%+v", hist.Entries)
	}
	if got, want := f.audioOf(0), len(h.rec.lastSent()); got != want || f.total.Load() != 1 {
		t.Fatalf("上游收到 %d 字节，录了 %d 字节（连了 %d 次）", got, want, f.total.Load())
	}
	f.waitIdle(t)
	if h.up.count() != 0 {
		t.Fatal("不该走整段识别")
	}

	// 关掉「边说边出字」：同一个模型松开后整段识别，没有预览。
	h.call("updateSettings", map[string]bool{"streaming": false})
	for len(h.events) > 0 {
		<-h.events
	}
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if !r.OK || r.Text != "你好 世界" {
		t.Fatalf("整段：%+v", r)
	}
	for len(h.events) > 0 {
		if s := <-h.events; s.Preview != "" || s.Live {
			t.Fatalf("关掉后不该有预览：%+v", s)
		}
	}
	f.waitIdle(t)
}

// 实时会话中途断了：用留着的整段录音改走整段识别，结果注明，只送一次；服务商拒绝（密钥不对）时不重试。
func TestRealtimeFallback(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)
	h.call("windowOpen", map[string]bool{"open": true})
	f.set(func(f *fakeRealtime) { f.breakConn = map[int]bool{0: true} })
	r := h.say(SourceHotkey, 600*time.Millisecond)
	if !r.OK || r.Text != "你好 世界" || !strings.Contains(r.Message, "已改用整段识别") {
		t.Fatalf("断了之后改整段：%+v", r)
	}
	if got := h.tools.take(); len(got) != 2 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("只送一次：%v", got)
	}
	if f.total.Load() != 2 || f.audioOf(1) != len(h.rec.lastSent()) {
		t.Fatalf("整段识别应当另开一次连接、送完整录音：%d 次，%d 字节", f.total.Load(), f.audioOf(1))
	}
	if e := h.history().Entries[0]; !strings.Contains(e.Delivery, "已改用整段识别") || e.Text != "你好 世界" {
		t.Fatalf("历史：%+v", e)
	}
	f.waitIdle(t)

	f.set(func(f *fakeRealtime) { f.deny = true })
	n := f.total.Load()
	r = h.say(SourceHotkey, 400*time.Millisecond)
	if r.OK || !strings.Contains(r.Message, "不认这把密钥") || f.total.Load() != n+1 {
		t.Fatalf("密钥不对不该重试：%+v（连了 %d 次）", r, f.total.Load()-n)
	}
	if len(h.tools.take()) != 0 {
		t.Fatal("失败不该送出")
	}
	f.waitIdle(t)
}

func TestRealtimeSkipsMisfireAndSilence(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)
	h.say(SourceHotkey, 180*time.Millisecond)
	h.rec.set(func(r *fakeRecorder) { r.tone = false })
	h.say(SourceHotkey, 450*time.Millisecond)
	f.waitIdle(t)
	if n := f.total.Load(); n != 0 || h.history().All != 0 || len(h.tools.take()) != 0 {
		t.Fatalf("误触和全程静音都不应连接识别服务，实际连接了 %d 次", n)
	}
}

func TestRealtimeFinalOnly(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)
	f.set(func(f *fakeRealtime) {
		f.noFinal = map[int]bool{0: true}
		f.finals = []string{"临时草稿", "完整定稿"}
	})
	r := h.say(SourceHotkey, 550*time.Millisecond)
	got := h.tools.take()
	if !r.OK || r.Text != "完整定稿" || f.total.Load() != 2 || len(got) != 2 || got[0] != "wl-copy:完整定稿" {
		t.Fatalf("只有预览时要重新获取定稿，只能送出定稿一次，结果 %+v，送出 %v", r, got)
	}
	f.set(func(f *fakeRealtime) { f.itemDeny = true })
	r = h.say(SourceHotkey, 550*time.Millisecond)
	if r.OK || f.total.Load() != 3 || len(h.tools.take()) != 0 {
		t.Fatalf("单句被拒绝不应重发音频，实际连接 %d 次，结果 %+v", f.total.Load(), r)
	}
}

// 取消（录音中、识别中）、误触、退出：实时连接都立刻关掉，什么也不送、不记。
func TestRealtimeCancel(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)

	// 录音中取消。
	h.core.StartRecording(SourceHotkey)
	waitState(t, h, func(s DictationStatus) bool { return s.Preview != "" })
	h.core.CancelDictation()
	f.waitIdle(t)
	if s := h.core.Dictation(); s.State != "idle" || s.Preview != "" {
		t.Fatalf("取消后：%+v", s)
	}

	// 误触：不识别，连接关掉。
	h.say(SourceHotkey, 50*time.Millisecond)
	f.waitIdle(t)

	// 识别中取消：上游定稿前取消，之后放行也不送出。
	block := make(chan struct{})
	f.set(func(f *fakeRealtime) { f.block = block })
	h.core.StartRecording(SourceHotkey)
	time.Sleep(400 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.State == "transcribing" })
	h.core.CancelDictation()
	f.waitIdle(t)
	close(block)
	time.Sleep(200 * time.Millisecond)
	if h.history().All != 0 || len(h.tools.take()) != 0 || h.up.count() != 0 {
		t.Fatal("取消的段不该送出、记历史或改走整段识别")
	}

	// 退出：录音中和识别中的连接都关掉。
	f.set(func(f *fakeRealtime) { f.block = make(chan struct{}) })
	h.core.StartRecording(SourceHotkey)
	time.Sleep(400 * time.Millisecond)
	h.core.StopRecording()
	h.core.StartRecording(SourceHotkey)
	waitState(t, h, func(s DictationStatus) bool { return s.State == "recording" && s.Preview != "" })
	if f.active.Load() != 2 {
		t.Fatalf("应当有两个连接开着：%d", f.active.Load())
	}
	h.core.Close()
	f.waitIdle(t)
	if h.history().All != 0 {
		t.Fatal("退出时取消的段不该记历史")
	}
}

// 连续说两段：第一段还在定稿时说第二段，预览只显示正在说的这段；结果按说话先后各送一次。
func TestRealtimeOrder(t *testing.T) {
	noPortal(t)
	h, f := realtimeHarness(t)
	block := make(chan struct{})
	f.set(func(f *fakeRealtime) {
		f.block = block
		f.finals = []string{"第一段。", "第二段。"}
	})
	h.core.StartRecording(SourceHotkey)
	time.Sleep(400 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.State == "transcribing" })
	h.core.StartRecording(SourceHotkey)
	waitState(t, h, func(s DictationStatus) bool {
		return s.State == "recording" && strings.HasPrefix("第二段", strings.TrimSpace(s.Preview)) && s.Preview != ""
	})
	time.Sleep(300 * time.Millisecond)
	h.core.StopRecording()
	waitState(t, h, func(s DictationStatus) bool { return s.Pending == 2 })
	close(block)
	waitState(t, h, func(s DictationStatus) bool { return s.State == "idle" && s.Pending == 0 && h.history().All == 2 })
	hist := h.history().Entries
	if hist[1].Text != "第一段" || hist[0].Text != "第二段" {
		t.Fatalf("顺序：%+v", hist)
	}
	if got := h.tools.take(); len(got) != 4 || got[0] != "wl-copy:第一段" || got[2] != "wl-copy:第二段" {
		t.Fatalf("各送一次、按顺序：%v", got)
	}
	f.waitIdle(t)
}
