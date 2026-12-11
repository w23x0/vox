package gemini

// 没有 Google 密钥，这里的测试是对照验证（协议对照厂商官方 SDK 发出的字节和官方文档样例）：
//
//   - *MatchesSDK：driver 连假服务器，发出的握手和消息逐项和 google-genai 3.7.0 的录音
//     （testdata/sdk_*.json，drivers/testdata/sdk_capture.py 录制）比。消息键先统一成 lowerCamelCase
//     （SDK 发混写，我们按官方 WebSocket 文档发 lowerCamelCase，protobuf JSON 两种都认），见 wsfake.CamelKeys。
//   - 其余：服务端消息用 google-genai 3.7.0 自带测试里的样例回放（[T] tests/live/test_live.py、
//     [R] tests/live/test_live_response.py），检查映射。构造的样例单独注明。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

// 录音里用的假密钥（sdk_capture.py 的 FAKE_GEMINI_KEY），不是真密钥。
const fakeKey = "vox-capture-not-a-real-key"

// [T] test_live.py 里的回包。
const (
	setupComplete = `{"setupComplete": {"sessionId": "test_session_id"}}`
	turnComplete  = `{"serverContent": {"turnComplete": true}}`
)

type session struct {
	in    chan contract.Frame
	out   *wsfake.Sink
	mu    sync.Mutex
	usage []contract.Usage
	done  chan error
}

func (s *session) usageSnapshot() []contract.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.Usage(nil), s.usage...)
}

// start 打开模型并开始 Run。pre 是 Run 开始前就排进 In 的帧（模拟兼容网关一开会话就送的 system 消息）。
func start(t *testing.T, raw, params string, pre ...contract.Frame) *session {
	t.Helper()
	m, err := Driver{}.Open(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := &session{in: make(chan contract.Frame, 64), out: wsfake.NewSink(), done: make(chan error, 1)}
	for _, f := range pre {
		s.in <- f
	}
	call := contract.Call{Mode: contract.Duplex, In: s.in, Out: s.out, Params: json.RawMessage(params),
		Report: func(u contract.Usage) { s.mu.Lock(); s.usage = append(s.usage, u); s.mu.Unlock() }}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	go func() { s.done <- m.Run(ctx, call) }()
	return s
}

func (s *session) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func cfg(srv *wsfake.Server, model, key string) string {
	return fmt.Sprintf(`{"model":%q,"endpoint":%q,"api_key":%q}`, model, srv.URL, key)
}

// reply：setup → setupComplete；audioStreamEnd → turnComplete（让 driver 立刻收尾）；其余按 extra。
func reply(extra map[string][]string) wsfake.Reply {
	return func(msg map[string]any) []string {
		if _, ok := msg["setup"]; ok {
			return append([]string{setupComplete}, extra["setup"]...)
		}
		if ri, ok := msg["realtimeInput"].(map[string]any); ok && ri["audioStreamEnd"] == true {
			return append(extra["end"], turnComplete)
		}
		return nil
	}
}

func compareCapture(t *testing.T, srv *wsfake.Server, capPath string) {
	t.Helper()
	cp := wsfake.Load(t, capPath)
	if got := srv.Path(); got != cp.Handshake.Path {
		t.Errorf("handshake path = %q, SDK sent %q", got, cp.Handshake.Path)
	}
	h := srv.Header()
	for name, want := range cp.Handshake.Headers {
		if wsfake.TelemetryHeaders(name) {
			continue
		}
		if got := h.Get(name); got != want {
			t.Errorf("header %s = %q, SDK sent %q", name, got, want)
		}
	}
	got := srv.Messages()
	if len(got) != len(cp.Messages) {
		t.Errorf("sent %d messages, SDK sent %d", len(got), len(cp.Messages))
	}
	for i := 0; i < min(len(got), len(cp.Messages)); i++ {
		g := wsfake.CamelKeys(wsfake.Generic(t, got[i]))
		w := wsfake.CamelKeys(wsfake.Generic(t, cp.Messages[i]))
		if !reflect.DeepEqual(g, w) {
			t.Errorf("message %d:\n ours %s\n  SDK %s", i, got[i], cp.Messages[i])
		}
	}
}

func audio(n int) []contract.Frame {
	var fs []contract.Frame
	for range n {
		fs = append(fs, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 640)}) // 20 ms @ 16 kHz
	}
	return fs
}

func TestLiveMatchesSDK(t *testing.T) {
	srv := wsfake.New(t, nil, reply(nil), nil)
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", fakeKey), `{"voice":"Kore"}`,
		contract.TextMessage(contract.RoleSystem, "be brief").Frame())
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	// 和 SDK 录音一样：100 ms 静音（5 帧 20 ms，driver 攒成一块）、一句文本、一条 assistant 历史，然后结束。
	for _, f := range audio(5) {
		s.in <- f
	}
	s.in <- contract.Text("hello")
	s.in <- contract.TextMessage(contract.RoleAssistant, "hi there").Frame()
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	compareCapture(t, srv, "testdata/sdk_live.json")
}

func TestTranslateMatchesSDK(t *testing.T) {
	srv := wsfake.New(t, nil, reply(nil), nil)
	s := start(t, cfg(srv, "gemini-4-live-translate", fakeKey), `{"target_language":"pl","echo_target_language":true}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	for _, f := range audio(5) {
		s.in <- f
	}
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	compareCapture(t, srv, "testdata/sdk_translate.json")
}

func outputs(s *session) []string {
	var got []string
	for _, f := range s.out.All() {
		switch {
		case f.Codec == contract.CodecCaption:
			var c contract.Caption
			_ = json.Unmarshal(f.Data, &c)
			got = append(got, fmt.Sprintf("%s %s ref=%s %q final=%v", c.Role, c.ID, c.Ref, c.Text, c.Final))
		case f.Kind == contract.KindAudio:
			got = append(got, fmt.Sprintf("audio %q", f.Data))
		case f.Kind == contract.KindText:
			got = append(got, fmt.Sprintf("text %q", f.Data))
		}
	}
	return got
}

func TestLiveEvents(t *testing.T) {
	events := []string{
		// [T] test_async_session_receive_transcription 的三条回包。
		`{"serverContent": {"inputTranscription": {"text": "test_input", "finished": true}}}`,
		`{"serverContent": {"outputTranscription": {"text": "test_output", "finished": false}}}`,
		// [T] test_async_session_receive_audio 的音频回包（"MDAwMDAw" = "000000"，mimeType 没写 rate）。
		`{"serverContent": {"modelTurn": {"parts":[{"inlineData": {"data": "MDAwMDAw", "mimeType": "audio/pcm" }}]}}}`,
		turnComplete,
		// [R] test_receive_server_content 的回包：文本 + usageMetadata（含 Vertex 才有的 candidates* 字段，应忽略）。
		`{"usageMetadata": {"promptTokenCount": 15, "responseTokenCount": 25, "candidatesTokenCount": 50, "totalTokenCount": 200,
		  "responseTokensDetails": [{"tokenCount": 20, "modality": "TEXT"}], "candidatesTokensDetails": [{"tokenCount": 10, "modality": "TEXT"}]},
		  "serverContent": {"modelTurn": {"parts": [{"text": "This is a simple response."}]}, "turnComplete": true,
		  "groundingMetadata": {"web_search_queries": ["test query"], "groundingChunks": [{"web": {"domain": "google.com", "title": "Search results"}}]}}}`,
	}
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": events}), nil)
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", "k"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.Kind == contract.KindText && f.Codec == contract.CodecText })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`source src-1 ref= "test_input" final=false`,
		`source src-1 ref= "test_input" final=true`, // finished: true
		`target tgt-1 ref=src-1 "test_output" final=false`,
		`audio "000000"`,
		`target tgt-1 ref=src-1 "test_output" final=true`, // turnComplete
		`text "This is a simple response."`,
	}
	if got := outputs(s); !reflect.DeepEqual(got, want) {
		t.Errorf("output:\n got %q\nwant %q", got, want)
	}
	if us := s.usageSnapshot(); len(us) != 1 || us[0] != (contract.Usage{InputTokens: 15, OutputTokens: 25}) {
		t.Errorf("usage = %+v", us)
	}
	// 两轮各一个 turn_end（都正常结束）；对 audioStreamEnd 回的那个空 turnComplete 不算一轮。
	stop := contract.TurnEnd{Reason: contract.TurnStop, Code: "turnComplete"}
	if got := s.out.TurnEnds(); !reflect.DeepEqual(got, []contract.TurnEnd{stop, stop}) {
		t.Errorf("turn ends = %+v", got)
	}
	// turn_end 在这一轮的内容之后：最后一帧是第二轮的 turn_end，倒数第二帧是它同一条消息里的文本。
	all := s.out.All()
	if n := len(all); n < 2 || !all[n-1].IsControl(contract.CtlTurnEnd) || string(all[n-2].Data) != "This is a simple response." {
		t.Errorf("turn_end not after content: %+v", all)
	}
}

func TestTranslateCaptions(t *testing.T) {
	// 构造的样例（翻译文档只给了打印 text 的代码，没有回包原文）：字段形状同 [T] 的转写回包。
	events := []string{
		`{"serverContent": {"inputTranscription": {"text": "Dzień dobry."}}}`,
		`{"serverContent": {"outputTranscription": {"text": "Good morning."}}}`,
		`{"serverContent": {"inputTranscription": {"text": " Jak się"}}}`,
		`{"serverContent": {"outputTranscription": {"text": " How are"}}}`,
	}
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": events}), nil)
	s := start(t, cfg(srv, "gemini-4-live-translate", "k"), `{"target_language":"en"}`)
	// 静默 captionIdle 后，进行中的句子自己定稿。
	s.out.WaitFor(t, func(f contract.Frame) bool { return strings.Contains(string(f.Data), `"How are","final":true`) })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`source src-1 ref= "Dzień dobry." final=false`,
		`target tgt-1 ref= "Good morning." final=false`,
		`source src-1 ref= "Dzień dobry." final=true`,
		`source src-2 ref= "Jak się" final=false`,
		`target tgt-1 ref= "Good morning." final=true`,
		`target tgt-2 ref= "How are" final=false`,
		`source src-2 ref= "Jak się" final=true`,
		`target tgt-2 ref= "How are" final=true`,
	}
	if got := outputs(s); !reflect.DeepEqual(got, want) {
		t.Errorf("output:\n got %q\nwant %q", got, want)
	}
}

func TestGoAwayThenClose(t *testing.T) {
	// [T] test_async_go_away 的 goAway 回包；之后服务端关闭连接（关闭码和原因是构造的）。
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": {`{"goAway": {"timeLeft": "10s"}}`}}),
		func(msg map[string]any) bool { _, ok := msg["setup"]; return ok })
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", "k"), `{}`)
	err := s.wait(t)
	if err == nil || !strings.Contains(err.Error(), "goAway") || !strings.Contains(err.Error(), "10s") {
		t.Fatalf("err = %v", err)
	}
}

func TestUsageDetails(t *testing.T) {
	// 构造的数字，字段名对照 https://ai.google.dev/api/live.md.txt#LiveUsageMetadata 与 ModalityTokenCount。
	u := usageMetadata{
		PromptTokenCount: 1000, CachedContentTokenCount: 300, ResponseTokenCount: 200, ThoughtsTokenCount: 50,
		PromptTokensDetails:   []modalityCount{{"TEXT", 400}, {"AUDIO", 500}, {"VIDEO", 100}},
		CacheTokensDetails:    []modalityCount{{"TEXT", 200}, {"AUDIO", 100}},
		ResponseTokensDetails: []modalityCount{{"AUDIO", 180}, {"TEXT", 20}},
	}
	want := contract.Usage{
		InputTokens: 1000, CacheReadTokens: 300, InputAudioTokens: 400, InputImageTokens: 100,
		OutputTokens: 250, ReasoningTokens: 50, OutputAudioTokens: 180,
	}
	if got := u.toContract(); got != want {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestBadInput(t *testing.T) {
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gemini-3.1-flash-live-preview","api_key":"k","endpoint":"http://127.0.0.1:1"}`))
	err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(`{"target_language":"en"}`), Report: func(contract.Usage) {}})
	if !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("target_language on chat model: err = %v", err)
	}
	// 翻译模型不能只出文字（文档只给了 AUDIO），在建连之前就报错。
	tm, _ := Driver{}.Open(json.RawMessage(`{"model":"gemini-4-live-translate","api_key":"k","endpoint":"http://127.0.0.1:1"}`))
	err = tm.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(`{"modality":"text"}`), Report: func(contract.Usage) {}})
	if !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("modality=text on translate model: err = %v", err)
	}
	// 翻译模型不收文本。
	srv := wsfake.New(t, nil, reply(nil), nil)
	s := start(t, cfg(srv, "gemini-4-live-translate", "k"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	s.in <- contract.Text("hello")
	if err := s.wait(t); !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("text on translate model: err = %v", err)
	}
}

func TestOpenConfig(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "g-env")
	m, err := Driver{}.Open(json.RawMessage(`{"model":"models/gemini-4-live-translate"}`))
	if err != nil {
		t.Fatal(err)
	}
	lm := m.(*liveModel)
	if !lm.translate || lm.key != "g-env" || lm.wsURL() != "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent" {
		t.Errorf("model = %+v url %s", lm.cfg, lm.wsURL())
	}
	spec := lm.Spec()
	if spec.Upstream != "google/gemini-4-live-translate" || spec.AudioIn.Rate != 16000 || spec.AudioOut.Rate != 24000 {
		t.Errorf("spec = %+v", spec)
	}
	t.Setenv("GOOGLE_API_KEY", "")
	if _, err := (Driver{}).Open(json.RawMessage(`{"model":"gemini-4-live"}`)); err == nil {
		t.Error("missing key should fail")
	}
	if _, err := (Driver{}).Open(json.RawMessage(`{"api_key":"k"}`)); err == nil {
		t.Error("missing model should fail")
	}
}

func TestUpstreamPriced(t *testing.T) {
	// Spec.Upstream 要能在目录里查到价。[R] 样例的用量（纯 token）能算出钱。
	c := catalog.Default()
	for _, id := range []string{"gemini-3.1-flash-live-preview", "gemini-4-live-translate"} {
		m, ok := c.Lookup("google", id)
		if !ok || m.Price == nil {
			t.Fatalf("google/%s not priced in catalog", id)
		}
	}
	m, _ := c.Lookup("google", "gemini-3.1-flash-live-preview")
	if cost, err := m.Price.CostUsage(contract.Usage{InputTokens: 15, OutputTokens: 25}); err != nil || cost <= 0 {
		t.Errorf("cost = %v, %v", cost, err)
	}
}

// 自定义地址：反代的路径前缀保留；官方地址照旧只取协议和主机。
func TestEndpointPathPrefix(t *testing.T) {
	const tail = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	cases := map[string]string{
		"https://generativelanguage.googleapis.com":         "wss://generativelanguage.googleapis.com" + tail,
		"https://generativelanguage.googleapis.com/v1beta/": "wss://generativelanguage.googleapis.com" + tail,
		"https://proxy.example.com/gemini/":                 "wss://proxy.example.com/gemini" + tail,
		"http://127.0.0.1:8080/a/b":                         "ws://127.0.0.1:8080/a/b" + tail,
	}
	for in, want := range cases {
		m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"gemini-4-live","endpoint":%q,"api_key":"k"}`, in)))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := m.(*liveModel).wsURL(); got != want {
			t.Errorf("%s: url = %q, want %q", in, got, want)
		}
	}
	if _, err := (Driver{}).Open(json.RawMessage(`{"model":"gemini-4-live","endpoint":"https://x/p?q=1","api_key":"k"}`)); err == nil {
		t.Error("query in endpoint should fail")
	}
}

func TestChannelConfig(t *testing.T) {
	d := Driver{}
	raw, err := d.ChannelConfig(contract.ChannelModel{Endpoint: "https://proxy.example.com/gemini", APIKey: "k", Model: "gemini-4-live-translate"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	if lm := m.(*liveModel); !lm.translate || lm.cfg.Endpoint != "https://proxy.example.com/gemini" || lm.key != "k" {
		t.Errorf("model = %+v", lm.cfg)
	}
	if _, err := d.ChannelConfig(contract.ChannelModel{Model: "x", API: "chat"}); err == nil {
		t.Error("Gemini 没有可选的接口类型，给了 api 应报错")
	}
}
