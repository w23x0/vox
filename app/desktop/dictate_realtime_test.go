package desktop

// dictate 插件边走边出字的流程测试：假麦克风 → 真实插件进程 → 宿主 models.transcribe.start/write/finish 能力
// → 本地假的百炼实时识别服务（WebSocket）。只验证插件和宿主的分工、预览与定稿、失败改整段。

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

type fakeDictateRealtime struct {
	t      *testing.T
	active atomic.Int32
	total  atomic.Int32

	mu        sync.Mutex
	audio     []int
	breakConn map[int]bool
}

const dictateRealtimeText = "你好，世界。"

func (f *fakeDictateRealtime) handler(w http.ResponseWriter, r *http.Request) {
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
	brk := f.breakConn[n]
	f.mu.Unlock()
	ctx := r.Context()
	send := func(v map[string]any) error {
		b, _ := json.Marshal(v)
		return conn.Write(ctx, websocket.MessageText, b)
	}
	send(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess"}})
	appends := 0
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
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
				return
			}
			rs := []rune(dictateRealtimeText)
			k := min(appends, len(rs))
			send(map[string]any{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_1", "text": string(rs[:k/2]), "stash": string(rs[k/2 : k])})
		case "session.finish":
			send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_1", "transcript": dictateRealtimeText})
			send(map[string]any{"type": "session.finished"})
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

func (f *fakeDictateRealtime) set(fn func(f *fakeDictateRealtime)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeDictateRealtime) audioOf(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.audio[n]
}

func (f *fakeDictateRealtime) waitIdle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f.active.Load() == 0 {
			return
		}
	}
	t.Fatalf("还有 %d 个实时识别连接没关", f.active.Load())
}

func dictateRealtimeSetup(t *testing.T) (*harness, *fakeDictateRealtime, string, ViewRef, func(over map[string]string)) {
	t.Helper()
	noPortal(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	h := newHarness(t)
	f := &fakeDictateRealtime{t: t}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	res := h.call("saveChannel", map[string]any{"channel": map[string]any{
		"name": "实时百炼", "driver": "dashscope", "endpoint": srv.URL,
		"models": []map[string]string{{"id": "qwen3-asr-flash-realtime"}},
	}})
	id := res.(map[string]any)["id"].(string)
	h.call("setKey", map[string]string{"id": id, "key": "sk-test-123"})
	profile := id + "/qwen3-asr-flash-realtime"
	ph := h.core.plugins
	pkg := dictatePackage(t)
	pluginID, err := ph.install(pkg)
	mustPlugin(t, err)
	mustPlugin(t, ph.setCapabilities(pluginID, []string{"models", "output", "notify", "microphone", "hotkey"}))
	on := true
	configure := func(over map[string]string) {
		mustPlugin(t, ph.configure(pluginID, &on, dictateSettings(profile, over), false))
	}
	configure(nil)
	ref := testView(t, ph, pluginID)
	return h, f, profile, ref, configure
}

func TestDictatePluginStreaming(t *testing.T) {
	h, f, _, ref, _ := dictateRealtimeSetup(t)
	ph := h.core.plugins
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"start"}`)))
	awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "recording" && v.Dictation.Live && len([]rune(v.Dictation.Preview)) >= 2
	})
	if got := h.tools.take(); len(got) != 0 {
		t.Fatalf("预览不该送出：%v", got)
	}
	time.Sleep(300 * time.Millisecond)
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"stop"}`)))
	v := awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.History.Total == 1 && v.Dictation.Last != nil
	})
	if !v.Dictation.Last.OK || v.Dictation.Last.Text != "你好 世界" || v.Dictation.Preview != "" || v.Dictation.Live {
		t.Fatalf("实时定稿不对：%+v", v.Dictation)
	}
	if got := h.tools.take(); len(got) != 1 || got[0] != "wl-copy:你好 世界" {
		t.Fatalf("窗口开始的录音应当只复制一次：%v", got)
	}
	if !v.History.Entries[0].Realtime || v.History.Entries[0].Text != "你好 世界" {
		t.Fatalf("历史应标记实时识别：%+v", v.History.Entries[0])
	}
	if got, want := f.audioOf(0), len(h.rec.lastSent()); got != want || f.total.Load() != 1 {
		t.Fatalf("上游收到 %d 字节，录了 %d 字节（连了 %d 次）", got, want, f.total.Load())
	}
	if h.up.count() != 0 {
		t.Fatal("实时成功不该再走整段识别")
	}
	f.waitIdle(t)
}

func TestDictatePluginStreamingFallback(t *testing.T) {
	h, f, _, ref, _ := dictateRealtimeSetup(t)
	f.set(func(f *fakeDictateRealtime) { f.breakConn = map[int]bool{0: true} })
	ph := h.core.plugins
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"start"}`)))
	time.Sleep(500 * time.Millisecond)
	mustPlugin(t, ph.viewEvent(ref, json.RawMessage(`{"record":"stop"}`)))
	v := awaitDictate(t, ph, ref, func(v dictateView) bool {
		return v.Dictation.State == "idle" && v.History.Total == 1 && v.Dictation.Last != nil
	})
	if !v.Dictation.Last.OK || v.Dictation.Last.Text != "你好 世界" || !strings.Contains(v.Dictation.Last.Message, "已改用整段识别") {
		t.Fatalf("实时中断应改走整段识别：%+v", v.Dictation.Last)
	}
	if f.total.Load() != 2 {
		t.Fatalf("实时中断应当另开一次整段识别连接，实际 %d 次", f.total.Load())
	}
	if got := f.audioOf(1); got != len(h.rec.lastSent()) {
		t.Fatalf("整段识别应收到完整录音：%d / %d 字节", got, len(h.rec.lastSent()))
	}
	f.waitIdle(t)
}
