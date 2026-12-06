package compatgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
)

// captionDriver 模拟一个实时翻译模型：每收到一帧音频，就吐一组原文 / 译文字幕快照和一段 16 kHz 音频；
// 收到 CtlInterrupt 时记下来（输出一条 "interrupted" 文本，并往 captInterrupted 里报一声），
// 收到 system 消息原样回一条文本。它不发 turn_end。
type captionDriver struct{}

// captInterrupted：captionDriver 把 "interrupted" 交给 hub 之后报一声（hub 同步投递，此时它已在网关的订阅队列里）。
var captInterrupted = make(chan struct{}, 1)

func (captionDriver) Open(json.RawMessage) (contract.Model, error) { return captionDriver{}, nil }

func (captionDriver) Spec() contract.Spec {
	f := &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}, AudioIn: f, AudioOut: f}
}

func (captionDriver) Run(ctx context.Context, c contract.Call) error {
	n := 0
	put := func(role, id, text string, final bool) error {
		b, _ := json.Marshal(contract.Caption{Role: role, ID: id, Text: text, Final: final})
		return c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
	}
	for f := range c.In {
		switch {
		case f.IsControl(contract.CtlInterrupt):
			_ = c.Out.Put(ctx, contract.Text("interrupted"))
			select {
			case captInterrupted <- struct{}{}:
			default:
			}
		case f.Kind == contract.KindText && f.Codec == contract.CodecMessage:
			var m contract.Message
			_ = json.Unmarshal(f.Data, &m)
			_ = c.Out.Put(ctx, contract.Text("params="+string(c.Params)+" "+m.Role+":"+m.Content[0].Text))
		case f.Kind == contract.KindAudio:
			n++
			src, tgt := "s"+string(rune('0'+n)), "t"+string(rune('0'+n))
			for _, e := range []error{
				put(contract.CaptionSource, src, "你好", false),
				put(contract.CaptionSource, src, "你好世界", true),
				put(contract.CaptionTarget, tgt, "Hello", false),
				put(contract.CaptionTarget, tgt, "Hello wor", false),
				put(contract.CaptionTarget, tgt, "Hello, world", true), // 改写：增量停在 "Hello wor"，done 给定稿
				c.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 320)}),
			} {
				if e != nil {
					return e
				}
			}
		}
	}
	return nil
}

// lateInterruptDriver 模拟一个发 turn_end、但处理打断慢的模型：收到 CtlInterrupt 先不回，
// 等下一个输入帧到了才回 "interrupted" + turn_end(interrupted)，再回答这一帧（"echo:<文本>" + turn_end(stop)）。
// 这等于「客户端 cancel 后马上 response.create，模型还没来得及处理打断」——最坏的先后顺序，每次都能复现。
type lateInterruptDriver struct{}

func (lateInterruptDriver) Open(json.RawMessage) (contract.Model, error) {
	return lateInterruptDriver{}, nil
}

func (lateInterruptDriver) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}}
}

func (lateInterruptDriver) Run(ctx context.Context, c contract.Call) error {
	pending := false
	for f := range c.In {
		if f.IsControl(contract.CtlInterrupt) {
			pending = true
			continue
		}
		if f.Kind != contract.KindText || f.Codec == contract.CodecMessage {
			continue
		}
		if pending {
			pending = false
			_ = c.Out.Put(ctx, contract.Text("interrupted"))
			_ = c.Out.Put(ctx, contract.EndTurn(contract.TurnInterrupted))
		}
		_ = c.Out.Put(ctx, contract.Text("echo:"+string(f.Data)))
		_ = c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
	}
	return nil
}

func init() {
	contract.Register("rt-test-captions", captionDriver{})
	contract.Register("rt-test-late-interrupt", lateInterruptDriver{})
}

const rtTok = "tok"

func rtServer(t *testing.T) *httptest.Server {
	t.Helper()
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo":    {Driver: "echo"},
		"echo16k": {Driver: "echo", Config: json.RawMessage(`{"audio":{"codec":"pcm16","rate":16000,"channels":1}}`)},
		"capt":    {Driver: "rt-test-captions"},
		"late":    {Driver: "rt-test-late-interrupt"},
	}}); err != nil {
		t.Fatal(err)
	}
	s := &server{resolve: gateway.HeaderResolver(eng, "local"), rtIdle: 150 * time.Millisecond, rtFirstWait: time.Second}
	srv := httptest.NewServer(gateway.Guard(s.mux(), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	t.Cleanup(srv.Close)
	return srv
}

type rtClient struct {
	t *testing.T
	c *websocket.Conn
}

func rtDial(t *testing.T, srv *httptest.Server, query string) *rtClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/realtime?"+query, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(rtReadLimit)
	t.Cleanup(func() { c.CloseNow() })
	cl := &rtClient{t, c}
	if ev := cl.next(); ev["type"] != "session.created" {
		t.Fatalf("first event: %v", ev)
	}
	return cl
}

func (cl *rtClient) send(ev string) {
	cl.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cl.c.Write(ctx, websocket.MessageText, []byte(ev)); err != nil {
		cl.t.Fatal(err)
	}
}

func (cl *rtClient) next() map[string]any {
	cl.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := cl.c.Read(ctx)
	if err != nil {
		cl.t.Fatalf("read: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal(b, &ev); err != nil {
		cl.t.Fatal(err)
	}
	return ev
}

// until 读事件直到类型为 typ，返回途中所有事件（含最后一个）。
func (cl *rtClient) until(typ string) []map[string]any {
	cl.t.Helper()
	var evs []map[string]any
	for {
		ev := cl.next()
		evs = append(evs, ev)
		if ev["type"] == typ {
			return evs
		}
	}
}

func types(evs []map[string]any) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev["type"].(string)
	}
	return out
}

func joined(evs []map[string]any, typ, key string) string {
	var b strings.Builder
	for _, ev := range evs {
		if ev["type"] == typ {
			b.WriteString(ev[key].(string))
		}
	}
	return b.String()
}

func TestRealtimeText(t *testing.T) {
	cl := rtDial(t, rtServer(t), "model=echo")
	cl.send(`{"type":"session.update","session":{"type":"realtime","output_modalities":["text"]}}`)
	if ev := cl.next(); ev["type"] != "session.updated" {
		t.Fatalf("session.update: %v", ev)
	}
	cl.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi "},{"type":"input_text","text":"there"}]}}`)
	cl.until("conversation.item.done")
	cl.send(`{"type":"response.create","response":{"metadata":{"k":"v"}}}`)
	evs := cl.until("response.done")
	want := []string{"response.created", "response.output_item.added", "conversation.item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.done", "response.content_part.done", "response.output_item.done",
		"conversation.item.done", "response.done"}
	if strings.Join(types(evs), " ") != strings.Join(want, " ") {
		t.Fatalf("events:\n got %v\nwant %v", types(evs), want)
	}
	done := evs[len(evs)-1]["response"].(map[string]any)
	if joined(evs, "response.output_text.delta", "delta") != "hi there" || done["status"] != "completed" ||
		done["metadata"].(map[string]any)["k"] != "v" {
		t.Fatalf("text/status: %v", done)
	}
	// 一个 response 进行中再 create → 报错；用了一个 rtFirstWait 后它自己结束。
	cl.send(`{"type":"response.create","event_id":"e1"}`)
	cl.next() // response.created
	cl.send(`{"type":"response.create","event_id":"e2"}`)
	ev := cl.next()
	if e := ev["error"].(map[string]any); e["code"] != "conversation_already_has_active_response" || e["event_id"] != "e2" {
		t.Fatalf("second response.create: %v", ev)
	}
	if ev := cl.next(); ev["type"] != "response.done" || len(ev["response"].(map[string]any)["output"].([]any)) != 0 {
		t.Fatalf("empty response: %v", ev)
	}
}

func tone(n int) []byte {
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rtRate))
	}
	return pcmBytes(pcm)
}

// TestRealtimeAudio：server_vad 模式下音频直接流给模型；echo16k 要 16 kHz，往返经过两次重采样。
func TestRealtimeAudio(t *testing.T) {
	cl := rtDial(t, rtServer(t), "model=echo16k")
	in := tone(rtRate) // 1 秒
	for off := 0; off < len(in); off += 4800 {
		cl.send(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(in[off:off+4800]) + `"}`)
	}
	evs := cl.until("response.done")
	var out []byte
	for _, ev := range evs {
		if ev["type"] == "response.output_audio.delta" {
			b, _ := base64.StdEncoding.DecodeString(ev["delta"].(string))
			out = append(out, b...)
		}
	}
	// 两次重采样各带几毫秒延迟和尾巴；长度差不超过 20 ms，波形对齐后高度相关。
	if d := len(in) - len(out); d < 0 || d > rtRate/50*2 {
		t.Fatalf("got %d bytes back, sent %d", len(out), len(in))
	}
	if c := bestCorr(samples(in), samples(out)); c < 0.99 {
		t.Fatalf("correlation %.4f", c)
	}
	if done := evs[len(evs)-1]["response"].(map[string]any); done["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["type"] != "output_audio" {
		t.Fatalf("output item: %v", done)
	}
	// server_vad 下 commit / clear 不支持。
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	if e := cl.next()["error"].(map[string]any); e["code"] != "unsupported_event" {
		t.Fatalf("commit: %v", e)
	}
}

func bestCorr(a, b []int16) float64 {
	best := 0.0
	for lag := 0; lag < 400 && lag < len(b); lag++ {
		var ab, aa, bb float64
		for i := 2000; i+lag < len(b) && i < len(a)-2000; i++ {
			x, y := float64(a[i]), float64(b[i+lag])
			ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
		}
		if c := ab / math.Sqrt(aa*bb); c > best {
			best = c
		}
	}
	return best
}

// TestRealtimeManual：turn_detection = null 时音频攒在网关，commit 成条目，response.create 才送进模型。
func TestRealtimeManual(t *testing.T) {
	cl := rtDial(t, rtServer(t), "model=echo")
	cl.send(`{"type":"session.update","session":{"audio":{"input":{"turn_detection":null}}}}`)
	if s := cl.next()["session"].(map[string]any); s["audio"].(map[string]any)["input"].(map[string]any)["turn_detection"] != nil {
		t.Fatalf("turn_detection not cleared: %v", s)
	}
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	if e := cl.next()["error"].(map[string]any); e["code"] != "input_audio_buffer_commit_empty" {
		t.Fatalf("empty commit: %v", e)
	}
	in := tone(4800)
	cl.send(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(in) + `"}`)
	cl.send(`{"type":"input_audio_buffer.clear"}`)
	cl.until("input_audio_buffer.cleared")
	cl.send(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(in) + `"}`)
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	evs := cl.until("conversation.item.done")
	if types(evs)[0] != "input_audio_buffer.committed" {
		t.Fatalf("commit events: %v", types(evs))
	}
	// 提交了但还没 response.create：模型什么都没听到，不该有输出。
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, b, err := cl.c.Read(ctx)
	cancel()
	if err == nil {
		t.Fatalf("unexpected event before response.create: %s", b)
	}
	// 上面超时的 Read 会让 coder/websocket 关掉连接，重新连一条测 response.create。
	cl = rtDial(t, rtServer(t), "model=echo")
	cl.send(`{"type":"session.update","session":{"audio":{"input":{"turn_detection":null}}}}`)
	cl.next()
	cl.send(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(in) + `"}`)
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	cl.send(`{"type":"response.create"}`)
	evs = cl.until("response.done")
	var out []byte
	for _, ev := range evs {
		if ev["type"] == "response.output_audio.delta" {
			b, _ := base64.StdEncoding.DecodeString(ev["delta"].(string))
			out = append(out, b...)
		}
	}
	if string(out) != string(in) { // 24 kHz 进出不重采样，应逐字节相同
		t.Fatalf("manual round trip: got %d bytes, want %d", len(out), len(in))
	}
}

// TestRealtimeCaptions：字幕快照 → 原文识别事件 / 译文转写增量；参数和 instructions 送到模型；cancel 发打断。
func TestRealtimeCaptions(t *testing.T) {
	cl := rtDial(t, rtServer(t), "model=capt&params="+`%7B%22target_language%22%3A%22en%22%7D`)
	cl.send(`{"type":"session.update","session":{"instructions":"be brief","audio":{"input":{"transcription":{"model":"whatever","language":"zh"}},"output":{"voice":"Cherry"}}}}`)
	cl.next()
	cl.send(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(tone(480)) + `"}`)
	// 会话一打开模型先把 instructions（system 消息）回成一段文本，紧接着是这段音频的字幕；
	// 中间没有停顿，所以落在同一个 response 里。
	evs := cl.until("response.done")
	got := joined(evs, "response.output_audio_transcript.delta", "delta")
	prefix, ok := strings.CutSuffix(got, "Hello wor")
	if !ok || !strings.Contains(prefix, `"source_language":"zh"`) || !strings.Contains(prefix, `"voice":"Cherry"`) ||
		!strings.Contains(prefix, `"target_language":"en"`) || !strings.HasSuffix(prefix, "system:be brief") {
		t.Fatalf("params / instructions / target deltas: %q", got)
	}
	if got := joined(evs, "conversation.item.input_audio_transcription.delta", "delta"); got != "你好世界" {
		t.Fatalf("source deltas: %q (%v)", got, types(evs))
	}
	var transcript string
	for _, ev := range evs {
		if ev["type"] == "response.output_audio_transcript.done" {
			transcript = ev["transcript"].(string)
		}
	}
	if transcript != prefix+"Hello, world" {
		t.Fatalf("final transcript %q", transcript)
	}
	// 会话已打开：改 voice 回错；改输出模态可以。
	cl.send(`{"type":"session.update","session":{"audio":{"output":{"voice":"Other"}}}}`)
	if e := cl.next()["error"].(map[string]any); e["param"] != "session.audio.output.voice" {
		t.Fatalf("voice change: %v", e)
	}
	cl.send(`{"type":"session.update","session":{"output_modalities":["text"]}}`)
	if ev := cl.next(); ev["type"] != "session.updated" {
		t.Fatalf("modalities change: %v", ev)
	}
	cl.send(`{"type":"response.cancel"}`)
	if e := cl.next()["error"].(map[string]any); e["code"] != "response_cancel_not_active" {
		t.Fatalf("cancel without response: %v", e)
	}
	cl.send(`{"type":"response.create"}`)
	cl.next() // response.created
	cl.send(`{"type":"response.cancel"}`)
	ev := cl.next()
	if r := ev["response"].(map[string]any); ev["type"] != "response.done" || r["status"] != "cancelled" ||
		r["status_details"].(map[string]any)["reason"] != "client_cancelled" {
		t.Fatalf("cancel: %v", ev)
	}
	// 模型对打断的回应（"interrupted"）属于被取消的那一轮，丢掉；下一次 response.create 正常。
	// 这个模型不发 turn_end，网关只能丢掉 response.create 时已经到了的残余，所以先等它真的到了
	// （以前不等，机器忙时残余晚到，落进新 response，偶发失败）。
	select {
	case <-captInterrupted:
	case <-time.After(5 * time.Second):
		t.Fatal("driver never saw the interrupt")
	}
	cl.send(`{"type":"conversation.item.create","item":{"type":"message","role":"system","content":[{"type":"input_text","text":"x"}]}}`)
	cl.until("conversation.item.done")
	cl.send(`{"type":"response.create"}`)
	evs = cl.until("response.done")
	if got := joined(evs, "response.output_text.delta", "delta"); !strings.HasSuffix(got, "system:x") || strings.Contains(got, "interrupted") {
		t.Fatalf("after cancel: %q", got)
	}
}

// TestRealtimeCancelThenCreate：发 turn_end 的模型，cancel 后马上 response.create、模型还没处理打断时，
// 被取消那一轮的残余（"interrupted" 和它的 turn_end）要丢掉，不能落进新 response、更不能把新 response 收成 cancelled。
func TestRealtimeCancelThenCreate(t *testing.T) {
	cl := rtDial(t, rtServer(t), "model=late")
	cl.send(`{"type":"session.update","session":{"output_modalities":["text"]}}`)
	cl.next()
	// 第一轮：正常回答，让网关知道这个模型发 turn_end。
	cl.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"a"}]}}`)
	cl.until("conversation.item.done")
	cl.send(`{"type":"response.create"}`)
	if evs := cl.until("response.done"); joined(evs, "response.output_text.delta", "delta") != "echo:a" {
		t.Fatalf("first: %v", types(evs))
	}
	// 第二轮：开一个空 response 再取消。
	cl.send(`{"type":"response.create"}`)
	cl.next() // response.created
	cl.send(`{"type":"response.cancel"}`)
	if ev := cl.next(); ev["type"] != "response.done" || ev["response"].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("cancel: %v", ev)
	}
	// 第三轮：紧接着提问。
	cl.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"b"}]}}`)
	cl.until("conversation.item.done")
	cl.send(`{"type":"response.create"}`)
	evs := cl.until("response.done")
	r := evs[len(evs)-1]["response"].(map[string]any)
	if got := joined(evs, "response.output_text.delta", "delta"); got != "echo:b" || r["status"] != "completed" {
		t.Fatalf("after cancel: %q status %v (%v)", got, r["status"], types(evs))
	}
	var created int
	for _, ev := range evs {
		if ev["type"] == "response.created" {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("responses opened: %d (%v)", created, types(evs))
	}
}

func TestRealtimeRejects(t *testing.T) {
	srv := rtServer(t)
	cl := rtDial(t, srv, "model=echo")
	cases := map[string]string{
		`{"type":"conversation.item.delete","item_id":"x"}`:                                                                              "unsupported_event",
		`{"type":"output_audio_buffer.clear"}`:                                                                                           "unsupported_event",
		`{"type":"session.frobnicate"}`:                                                                                                  "unsupported_event",
		`{"type":"session.update","session":{"tools":[{"type":"function","name":"f"}]}}`:                                                 "unsupported_parameter",
		`{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcmu"}}}}}`:                                       "unsupported_parameter",
		`{"type":"session.update","session":{"audio":{"input":{"turn_detection":{"type":"server_vad","threshold":0.5}}}}}`:               "unsupported_parameter",
		`{"type":"session.update","session":{"type":"transcription"}}`:                                                                   "unsupported_parameter",
		`{"type":"session.update","session":{"prompt":{"id":"p"}}}`:                                                                      "unsupported_parameter",
		`{"type":"conversation.item.create","item":{"type":"function_call_output","call_id":"c","output":"x"}}`:                          "unsupported_parameter",
		`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"x"}]}}`: "unsupported_parameter",
		`{"type":"response.create","response":{"instructions":"x"}}`:                                                                     "unsupported_parameter",
		`{"type":"response.create","response":{"conversation":"none"}}`:                                                                  "unsupported_parameter",
		`{"type":"input_audio_buffer.append","audio":"!!"}`:                                                                              "invalid_value",
		`not json`: "invalid_json",
	}
	for ev, code := range cases {
		cl.send(ev)
		got := cl.next()
		if got["type"] != "error" || got["error"].(map[string]any)["code"] != code {
			t.Errorf("%s: got %v, want code %s", ev, got, code)
		}
	}
	// 被拒的 session.update 整个不生效：输出模态还是默认的 audio。
	cl.send(`{"type":"session.update","session":{}}`)
	if m := cl.next()["session"].(map[string]any)["output_modalities"].([]any); len(m) != 1 || m[0] != "audio" {
		t.Fatalf("modalities after rejected updates: %v", m)
	}
}

func TestRealtimeHandshake(t *testing.T) {
	srv := rtServer(t)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime?model=echo"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 浏览器写法：令牌放在子协议里，服务端只回选 "realtime"。
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{"realtime", gateway.RealtimeKeyProtocol + rtTok}})
	if err != nil {
		t.Fatal(err)
	}
	if c.Subprotocol() != "realtime" || resp.Header.Get("Sec-WebSocket-Protocol") != "realtime" {
		t.Fatalf("subprotocol: %q", c.Subprotocol())
	}
	c.CloseNow()

	for name, opts := range map[string]*websocket.DialOptions{
		"no token":        nil,
		"bad bearer":      {HTTPHeader: http.Header{"Authorization": {"Bearer nope"}}},
		"bad subprotocol": {Subprotocols: []string{"realtime", gateway.RealtimeKeyProtocol + "nope"}},
		"foreign origin":  {HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}, "Origin": {"https://evil.example"}}},
	} {
		_, resp, err := websocket.Dial(ctx, url, opts)
		if err == nil || resp == nil || (resp.StatusCode != 401 && resp.StatusCode != 403) {
			t.Errorf("%s: want 401/403, got %v %v", name, resp, err)
		}
	}
	hdr := http.Header{"Authorization": {"Bearer " + rtTok}}
	for q, want := range map[string]int{"": 400, "model=nope": 404, "model=echo&intent=other": 400, "intent=transcription&model=nope": 404, "intent=transcription&params=[1]": 400, "model=echo&params=[1]": 400} {
		_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/realtime?"+q, &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != want {
			t.Errorf("%q: want %d, got %v %v", q, want, resp, err)
		}
	}
}
