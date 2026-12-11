package openai

// 没有 OpenAI 密钥，这里的测试是对照验证（协议对照厂商官方 SDK 发出的字节和官方文档样例）：
//
//   - *MatchesSDK：driver 连假服务器，发出的握手和消息逐项和 openai-python 3.65.0 的录音
//     （testdata/sdk_*.json，drivers/testdata/sdk_capture.py 录制）比；
//   - 其余：服务端事件用官方 API 参考里的样例回放，检查映射。样例出处写在每条旁边，均为 2026-12-06 取：
//     [TR] https://developers.openai.com/api/reference/resources/realtime/translation-server-events.md
//     [RT] https://developers.openai.com/api/reference/resources/realtime/server-events.md
//     [CC] https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create.md

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

// 录音里用的假密钥（sdk_capture.py 的 FAKE_OPENAI_KEY），不是真密钥。
const fakeKey = "sk-vox-capture-not-a-real-key"

type session struct {
	in    chan contract.Frame
	out   *wsfake.Sink
	mu    sync.Mutex
	usage []contract.Usage
	done  chan error
}

func start(t *testing.T, raw string, params string) *session {
	t.Helper()
	m, err := Driver{}.Open(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := &session{in: make(chan contract.Frame, 64), out: wsfake.NewSink(), done: make(chan error, 1)}
	call := contract.Call{Mode: contract.Duplex, In: s.in, Out: s.out, Params: json.RawMessage(params),
		Report: func(u contract.Usage) { s.mu.Lock(); s.usage = append(s.usage, u); s.mu.Unlock() }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	go func() { s.done <- m.Run(ctx, call) }()
	return s
}

func (s *session) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func typeOf(msg map[string]any) string { s, _ := msg["type"].(string); return s }

// compareCapture 比握手（路径 + 协议相关的头）和每条消息。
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
		g, w := wsfake.Generic(t, got[i]), wsfake.Generic(t, cp.Messages[i])
		if !reflect.DeepEqual(g, w) {
			t.Errorf("message %d:\n ours %s\n  SDK %s", i, got[i], cp.Messages[i])
		}
	}
}

// —— 实时翻译 ——

// [TR] session.created / session.updated / session.closed 的 Example 原文。
const (
	trCreated = `{"type":"session.created","event_id":"event_123","session":{"id":"sess_123","type":"translation","model":"gpt-realtime-translate","expires_at":1714857600,"audio":{"input":{"transcription":{"model":"gpt-realtime-whisper","language":"en"},"noise_reduction":{"type":"near_field"}},"output":{"language":"fr"}}}}`
	trUpdated = `{"type":"session.updated","event_id":"event_124","session":{"id":"sess_123","type":"translation","model":"gpt-realtime-translate","expires_at":1714857600,"audio":{"input":{"transcription":{"model":"gpt-realtime-whisper","language":"en"},"noise_reduction":{"type":"near_field"}},"output":{"language":"es"}}}}`
	trClosed  = `{"event_id":"event_987","type":"session.closed"}`
)

func trReply(extra ...string) wsfake.Reply {
	return func(msg map[string]any) []string {
		switch typeOf(msg) {
		case "session.update":
			return append([]string{trUpdated}, extra...)
		case "session.close":
			return []string{trClosed}
		}
		return nil
	}
}

func TestTranslationMatchesSDK(t *testing.T) {
	srv := wsfake.New(t, []string{trCreated}, trReply(), nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-translate","endpoint":%q,"api_key":%q}`, srv.URL+"/v1", fakeKey), `{"target_language":"es"}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	// 和 SDK 录音里一样：200 ms 24 kHz 静音，分成 10 帧 20 ms 送，driver 应攒成一块。
	for range 10 {
		s.in <- contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 960)}
	}
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	compareCapture(t, srv, "testdata/sdk_translation.json")
	if us := s.usageSnapshot(); len(us) != 0 {
		t.Errorf("translation must not report usage (upstream gives none), got %+v", us)
	}
}

func TestTranslationEvents(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0}
	events := []string{
		// [TR] session.input_transcript.delta / session.output_transcript.delta 的 Example 原文。
		`{"event_id":"event_125","type":"session.input_transcript.delta","delta":" hear","elapsed_ms":1200}`,
		`{"event_id":"event_124","type":"session.output_transcript.delta","delta":" escuch","elapsed_ms":1200}`,
		// [TR] session.output_audio.delta 的 Example，只把占位的 "Base64EncodedAudioDelta"（不是合法 base64）换成真数据。
		`{"event_id":"event_123","type":"session.output_audio.delta","delta":"` + base64.StdEncoding.EncodeToString(pcm) + `","sample_rate":24000,"channels":1,"format":"pcm16","elapsed_ms":1200}`,
		// 下面两条是构造的（文档样例只有半个词），用来看分句：句号后跟空格收句。
		`{"type":"session.output_transcript.delta","delta":"o. Hola"}`,
		`{"type":"session.input_transcript.delta","delta":" you."}`,
	}
	srv := wsfake.New(t, []string{trCreated}, trReply(events...), nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-translate","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{"target_language":"es"}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.Kind == contract.KindAudio })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	var audio []byte
	for _, f := range s.out.All() {
		if f.Kind == contract.KindAudio {
			audio = append(audio, f.Data...)
		}
	}
	if string(audio) != string(pcm) {
		t.Errorf("audio = %v", audio)
	}
	type cap struct {
		role, id, text string
		final          bool
	}
	var got []cap
	for _, c := range s.out.Captions() {
		got = append(got, cap{c.Role, c.ID, c.Text, c.Final})
	}
	want := []cap{
		{"source", "src-1", "hear", false},
		{"target", "tgt-1", "escuch", false},
		{"target", "tgt-1", "escucho.", true},
		{"target", "tgt-2", "Hola", false},
		{"source", "src-1", "hear you.", false},
		// session.closed：没收尾的句子都定稿。
		{"source", "src-1", "hear you.", true},
		{"target", "tgt-2", "Hola", true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("captions:\n got %+v\nwant %+v", got, want)
	}
}

// [TR] / [RT] error 的 Example 原文（两页的样例相同）。
const errEvent = `{"event_id":"event_890","type":"error","error":{"type":"invalid_request_error","code":"invalid_event","message":"The 'type' field is missing.","param":null,"event_id":"event_567"}}`

func TestTranslationRecoverableError(t *testing.T) {
	// 握手之后的 error：可恢复，发 TurnEnd{error}，会话照常走到 session.closed。
	srv := wsfake.New(t, []string{trCreated}, trReply(errEvent), nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-translate","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlTurnEnd) })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	want := []contract.TurnEnd{{Reason: contract.TurnError, Code: "invalid_event", Message: "The 'type' field is missing."}}
	if got := s.out.TurnEnds(); !reflect.DeepEqual(got, want) {
		t.Errorf("turn ends = %+v, want %+v", got, want)
	}
}

func TestTranslationFatalErrors(t *testing.T) {
	cfg := func(srv *wsfake.Server) string {
		return fmt.Sprintf(`{"model":"gpt-realtime-translate","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1")
	}
	// 1. 握手阶段（回 session.update 的是 error 而不是 session.updated）：致命。
	srv := wsfake.New(t, []string{trCreated}, func(msg map[string]any) []string {
		if typeOf(msg) == "session.update" {
			return []string{errEvent}
		}
		return nil
	}, nil)
	err := start(t, cfg(srv), `{}`).wait(t)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamBadRequest || ue.Code != "invalid_event" {
		t.Errorf("handshake error: err = %v", err)
	}
	// 2. 握手之后 error，随后服务端关连接（关闭码是构造的）：那条 error 就是会话的结束原因。
	srv = wsfake.NewClosing(t, []string{trCreated}, trReply(errEvent),
		func(msg map[string]any) bool { return typeOf(msg) == "session.update" }, 1011, "bye")
	s := start(t, cfg(srv), `{}`)
	err = s.wait(t)
	if !errors.As(err, &ue) || ue.Code != "invalid_event" || !strings.Contains(err.Error(), "1011") {
		t.Errorf("error then close: err = %v", err)
	}
	if got := s.out.TurnEnds(); len(got) != 1 || got[0].Reason != contract.TurnError {
		t.Errorf("turn ends = %+v", got)
	}
}

func TestTranslationBadParams(t *testing.T) {
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gpt-realtime-translate","api_key":"k","endpoint":"http://127.0.0.1:1/v1"}`))
	// modality=text：翻译会话没有输出模态字段，不能只出文字（contract.LiveTranslate 的统一参数）。
	for _, p := range []string{`{"source_language":"en"}`, `{"voice":"marin"}`, `{"modality":"text"}`} {
		err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(p), Report: func(contract.Usage) {}})
		if !errors.Is(err, contract.ErrBadInput) {
			t.Errorf("%s: err = %v, want ErrBadInput", p, err)
		}
	}
}

// —— 实时对话 ——

// [RT] response.done 的 Example 原文。
const rtDone = `{"type":"response.done","event_id":"event_CCXHxcMy86rrKhBLDdqCh","response":{"object":"realtime.response","id":"resp_CCXHw0UJld10EzIUXQCNh","status":"completed","status_details":null,"output":[{"id":"item_CCXHwGjjDUfOXbiySlK7i","type":"message","status":"completed","role":"assistant","content":[{"type":"output_audio","transcript":"Loud and clear! I can hear you perfectly. How can I help you today?"}]}],"conversation_id":"conv_CCXHsurMKcaVxIZvaCI5m","output_modalities":["audio"],"max_output_tokens":"inf","audio":{"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"alloy"}},"usage":{"total_tokens":253,"input_tokens":132,"output_tokens":121,"input_token_details":{"text_tokens":119,"audio_tokens":13,"image_tokens":0,"cached_tokens":64,"cached_tokens_details":{"text_tokens":64,"audio_tokens":0,"image_tokens":0}},"output_token_details":{"text_tokens":30,"audio_tokens":91}},"metadata":null}}`

// [RT] session.updated 的 Example，删掉了 tools / instructions 长文本（driver 只看 type）。
const rtSession = `{"type":"realtime","object":"realtime.session","id":"sess_C9G8l3zp50uFv4qgxfJ8o","model":"gpt-realtime-2025-08-28","output_modalities":["audio"],"expires_at":1756324832,"audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"transcription":null,"noise_reduction":null,"turn_detection":{"type":"server_vad","threshold":0.5,"prefix_padding_ms":300,"silence_duration_ms":200,"idle_timeout_ms":null,"create_response":true,"interrupt_response":true}},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin","speed":1}}}`

func TestRealtimeMatchesSDK(t *testing.T) {
	reply := func(msg map[string]any) []string {
		switch typeOf(msg) {
		case "session.update":
			return []string{`{"type":"session.updated","event_id":"event_2","session":` + rtSession + `}`}
		case "response.create":
			return []string{
				`{"type":"response.created","event_id":"e1","response":{"id":"resp_001","status":"in_progress"}}`,
				// [RT] response.output_audio_transcript.delta 的 Example 原文。
				`{"event_id":"event_4546","type":"response.output_audio_transcript.delta","response_id":"resp_001","item_id":"msg_008","output_index":0,"content_index":0,"delta":"Hello, how can I a"}`,
			}
		case "response.cancel":
			return []string{rtDone}
		}
		return nil
	}
	srv := wsfake.New(t, []string{`{"type":"session.created","event_id":"event_1","session":` + rtSession + `}`}, reply, nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-2","endpoint":%q,"api_key":%q,"transcription_model":"gpt-4o-mini-transcribe"}`, srv.URL+"/v1", fakeKey),
		`{"voice":"marin","source_language":"en"}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	s.in <- contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 9600)}
	s.in <- contract.TextMessage(contract.RoleSystem, "be brief").Frame()
	s.in <- contract.Text("hello")
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.Codec == contract.CodecCaption })
	s.in <- contract.Control(contract.CtlInterrupt, nil)
	// 等 response.cancel 换回的 response.done 被处理（active 清掉）再关输入，Run 应立即返回。
	waitUntil(t, func() bool { return len(s.usageSnapshot()) > 0 })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	compareCapture(t, srv, "testdata/sdk_realtime.json")

	// [RT] response.done 样例的 usage：input 132（text 119 含缓存 64 + audio 13），output 121（text 30 + audio 91）。
	want := contract.Usage{InputTokens: 132, OutputTokens: 121, CacheReadTokens: 64, InputAudioTokens: 13, OutputAudioTokens: 91}
	if us := s.usageSnapshot(); len(us) != 1 || us[0] != want {
		t.Errorf("usage = %+v, want [%+v]", us, want)
	}
}

func (s *session) usageSnapshot() []contract.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.Usage(nil), s.usage...)
}

func TestRealtimeEvents(t *testing.T) {
	events := []string{
		// [RT] input_audio_buffer.committed / conversation.item.input_audio_transcription.delta / .completed 的 Example 原文
		// （committed 的 item_id 和转写的 item_id 在文档里本来就不是同一个例子）。
		`{"event_id":"event_1121","type":"input_audio_buffer.committed","previous_item_id":"msg_001","item_id":"msg_002"}`,
		`{"type":"conversation.item.input_audio_transcription.delta","event_id":"event_CCXGRxsAimPAs8kS2Wc7Z","item_id":"item_CCXGQ4e1ht4cOraEYcuR2","content_index":0,"delta":"Hey","obfuscation":"aLxx0jTEciOGe"}`,
		`{"type":"conversation.item.input_audio_transcription.completed","event_id":"event_CCXGRvtUVrax5SJAnNOWZ","item_id":"item_CCXGQ4e1ht4cOraEYcuR2","content_index":0,"transcript":"Hey, can you hear me?","usage":{"type":"tokens","total_tokens":22,"input_tokens":13,"input_token_details":{"text_tokens":0,"audio_tokens":13},"output_tokens":9}}`,
		`{"type":"response.created","event_id":"e1","response":{"id":"resp_001","status":"in_progress"}}`,
		// [RT] response.output_audio_transcript.delta / .done、response.output_audio.delta（占位 base64 换成真数据）、
		// response.output_text.delta 的 Example 原文。
		`{"event_id":"event_4546","type":"response.output_audio_transcript.delta","response_id":"resp_001","item_id":"msg_008","output_index":0,"content_index":0,"delta":"Hello, how can I a"}`,
		`{"event_id":"event_4950","type":"response.output_audio.delta","response_id":"resp_001","item_id":"msg_008","output_index":0,"content_index":0,"delta":"AQACAA=="}`,
		`{"event_id":"event_4748","type":"response.output_audio_transcript.done","response_id":"resp_001","item_id":"msg_008","output_index":0,"content_index":0,"transcript":"Hello, how can I assist you today?"}`,
		`{"event_id":"event_4142","type":"response.output_text.delta","response_id":"resp_001","item_id":"msg_007","output_index":0,"content_index":0,"delta":"Sure, I can h"}`,
		rtDone,
	}
	reply := func(msg map[string]any) []string {
		if typeOf(msg) == "session.update" {
			return append([]string{`{"type":"session.updated","session":` + rtSession + `}`}, events...)
		}
		return nil
	}
	srv := wsfake.New(t, []string{`{"type":"session.created","session":` + rtSession + `}`}, reply, nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-2","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.Kind == contract.KindText && f.Codec == contract.CodecText })
	waitUntil(t, func() bool { return len(s.usageSnapshot()) > 0 })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range s.out.All() {
		switch {
		case f.Codec == contract.CodecCaption:
			var c contract.Caption
			_ = json.Unmarshal(f.Data, &c)
			got = append(got, fmt.Sprintf("%s %s ref=%s %q final=%v", c.Role, c.ID, c.Ref, c.Text, c.Final))
		case f.Kind == contract.KindAudio:
			got = append(got, fmt.Sprintf("audio %v", f.Data))
		case f.Kind == contract.KindText:
			got = append(got, fmt.Sprintf("text %q", f.Data))
		}
	}
	want := []string{
		`source item_CCXGQ4e1ht4cOraEYcuR2 ref= "Hey" final=false`,
		`source item_CCXGQ4e1ht4cOraEYcuR2 ref= "Hey, can you hear me?" final=true`,
		`target msg_008 ref=msg_002 "Hello, how can I a" final=false`,
		`audio [1 0 2 0]`,
		`target msg_008 ref=msg_002 "Hello, how can I assist you today?" final=true`,
		`text "Sure, I can h"`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("output:\n got %q\nwant %q", got, want)
	}
}

func TestRealtimeTurnEnds(t *testing.T) {
	// response.done 的各种 status。只有第一条（completed）是 [RT] 样例原文（rtDone）；其余是构造的，
	// 形状和取值对照 openai-python types/realtime/realtime_response_status.py（status_details 的 type / reason /
	// error{type, code, message}，reason 的四个取值）。
	done := func(status, details string) string {
		return `{"type":"response.done","response":{"id":"r","status":"` + status + `","status_details":` + details + `}}`
	}
	created := `{"type":"response.created","response":{"id":"r","status":"in_progress"}}`
	events := []string{
		created, rtDone,
		created, done("cancelled", `{"type":"cancelled","reason":"turn_detected"}`),
		created, done("cancelled", `{"type":"cancelled","reason":"client_cancelled"}`),
		created, done("incomplete", `{"type":"incomplete","reason":"max_output_tokens"}`),
		created, done("incomplete", `{"type":"incomplete","reason":"content_filter"}`),
		created, done("failed", `{"type":"failed","error":{"type":"server_error","code":"internal","message":"boom"}}`),
		// 没有 response 进行中时来的 error（[RT] 样例）：可恢复，发 TurnEnd{error}。
		errEvent,
		// response_cancel_not_active（码名见 openai-python resources/realtime/realtime.py 对 response.cancel 的说明：
		// 没有可取消的 response 时服务端回 error；事件是构造的）：忽略。
		`{"type":"error","error":{"type":"invalid_request_error","code":"response_cancel_not_active","message":"no active response"}}`,
	}
	reply := func(msg map[string]any) []string {
		if typeOf(msg) == "session.update" {
			return append([]string{`{"type":"session.updated","session":` + rtSession + `}`}, events...)
		}
		return nil
	}
	srv := wsfake.New(t, []string{`{"type":"session.created","session":` + rtSession + `}`}, reply, nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-2","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{}`)
	waitUntil(t, func() bool { return len(s.out.TurnEnds()) == 7 })
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	want := []contract.TurnEnd{
		{Reason: contract.TurnStop, Code: "completed"},
		{Reason: contract.TurnInterrupted, Code: "turn_detected"},
		{Reason: contract.TurnInterrupted, Code: "client_cancelled"},
		{Reason: contract.TurnLength, Code: "max_output_tokens"},
		{Reason: contract.TurnContentFilter, Code: "content_filter"},
		{Reason: contract.TurnError, Code: "internal", Message: "boom"},
		{Reason: contract.TurnError, Code: "invalid_event", Message: "The 'type' field is missing."},
	}
	if got := s.out.TurnEnds(); !reflect.DeepEqual(got, want) {
		t.Errorf("turn ends:\n got %+v\nwant %+v", got, want)
	}
}

func TestRealtimeErrorDuringResponse(t *testing.T) {
	// response 进行中来的 error 不单独发 TurnEnd（等 response.done）；之后服务端关连接 → 致命，结束原因是那条 error。
	// 事件取值是构造的（形状同 [RT] error 样例）；关闭码是构造的。
	srv := wsfake.NewClosing(t, []string{`{"type":"session.created","session":` + rtSession + `}`}, func(msg map[string]any) []string {
		if typeOf(msg) == "session.update" {
			return []string{`{"type":"session.updated","session":` + rtSession + `}`,
				`{"type":"response.created","response":{"id":"r","status":"in_progress"}}`,
				`{"type":"error","error":{"type":"insufficient_quota","code":"insufficient_quota","message":"You exceeded your current quota"}}`}
		}
		return nil
	}, func(msg map[string]any) bool { return typeOf(msg) == "session.update" }, 1008, "quota")
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-2","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{}`)
	err := s.wait(t)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission || ue.Code != "insufficient_quota" {
		t.Errorf("err = %v", err)
	}
	if got := s.out.TurnEnds(); len(got) != 0 {
		t.Errorf("turn ends = %+v, want none", got)
	}
}

func TestRealtimeBadMessage(t *testing.T) {
	srv := wsfake.New(t, []string{`{"type":"session.created","session":` + rtSession + `}`}, func(msg map[string]any) []string {
		if typeOf(msg) == "session.update" {
			return []string{`{"type":"session.updated","session":` + rtSession + `}`}
		}
		return nil
	}, nil)
	s := start(t, fmt.Sprintf(`{"model":"gpt-realtime-2","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return f.IsControl(contract.CtlReady) })
	s.in <- contract.Frame{Kind: contract.KindText, Codec: contract.CodecMessage, Data: []byte(`{"role":"tool","content":[]}`)}
	if err := s.wait(t); !errors.Is(err, contract.ErrBadInput) {
		t.Fatalf("err = %v, want ErrBadInput", err)
	}
}

// —— Chat Completions ——

func TestChat(t *testing.T) {
	// [CC] Example 的 Response example 原文。
	unary := `{"id":"chatcmpl-B9MBs8CjcvOU2jLn4n570S5qMJKcT","object":"chat.completion","created":1741569952,"model":"gpt-6.2-astra","choices":[{"index":0,"message":{"role":"assistant","content":"Hello! How can I assist you today?","refusal":null,"annotations":[]},"logprobs":null,"finish_reason":"stop"}],"usage":{"prompt_tokens":19,"completion_tokens":10,"total_tokens":29,"prompt_tokens_details":{"cached_tokens":0,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}},"service_tier":"default"}`
	// [CC] Streaming 的 Response 原文，最后补一个 include_usage 的块（文档说 usage 在 choices 为空的最后一块，数字是构造的）。
	stream := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-6.2-astra", "system_fingerprint": "fp_44709d6fcb", "choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-6.2-astra", "system_fingerprint": "fp_44709d6fcb", "choices":[{"index":0,"delta":{"content":"Hello"},"logprobs":null,"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-6.2-astra", "system_fingerprint": "fp_44709d6fcb", "choices":[{"index":0,"delta":{},"logprobs":null,"finish_reason":"stop"}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":2}}}

data: [DONE]

`
	var gotBody map[string]any
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if gotBody["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, stream)
			return
		}
		fmt.Fprint(w, unary)
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"gpt-4.1-mini","endpoint":%q,"api_key":"sk-x"}`, srv.URL+"/v1")))
	if err != nil {
		t.Fatal(err)
	}
	run := func(mode contract.Mode) (string, []contract.Usage) {
		in := make(chan contract.Frame, 2)
		in <- contract.TextMessage(contract.RoleSystem, "You are a helpful assistant.").Frame()
		in <- contract.Text("Hello!")
		close(in)
		out := wsfake.NewSink()
		var us []contract.Usage
		err := m.Run(context.Background(), contract.Call{Mode: mode, In: in, Out: out, Params: json.RawMessage(`{"temperature":0.2}`), Report: func(u contract.Usage) { us = append(us, u) }})
		if err != nil {
			t.Fatal(err)
		}
		var text string
		for _, f := range out.All() {
			if f.Kind == contract.KindText {
				text += string(f.Data)
			}
		}
		if te := out.TurnEnds(); len(te) != 1 || te[0] != (contract.TurnEnd{Reason: contract.TurnStop, Code: "stop"}) {
			t.Errorf("%v: turn ends = %+v", mode, te)
		}
		return text, us
	}
	text, us := run(contract.Unary)
	if text != "Hello! How can I assist you today?" || len(us) != 1 || us[0] != (contract.Usage{InputTokens: 19, OutputTokens: 10}) {
		t.Errorf("unary: %q %+v", text, us)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-x" || gotBody["model"] != "gpt-4.1-mini" || gotBody["temperature"] != 0.2 {
		t.Errorf("request: %s %s %v", gotPath, gotAuth, gotBody)
	}
	// [CC] Example 请求体里的 messages 形状（role + 字符串 content）。
	wantMsgs := wsfake.Generic(t, []byte(`[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"Hello!"}]`))
	if !reflect.DeepEqual(gotBody["messages"], wantMsgs) {
		t.Errorf("messages = %v", gotBody["messages"])
	}
	text, us = run(contract.ServerStream)
	if text != "Hello" || len(us) != 1 || us[0] != (contract.Usage{InputTokens: 7, OutputTokens: 3, CacheReadTokens: 5, ReasoningTokens: 2}) {
		t.Errorf("stream: %q %+v", text, us)
	}
}

func TestOpenConfig(t *testing.T) {
	t.Setenv("VOX_TEST_OPENAI_KEY", "sk-env")
	cases := []struct {
		raw  string
		want string // 模型类型名；空 = 期望报错
	}{
		{`{"model":"gpt-realtime-translate","api_key_env":"VOX_TEST_OPENAI_KEY"}`, "*openai.translationModel"},
		{`{"model":"gpt-realtime-2","api_key_env":"VOX_TEST_OPENAI_KEY"}`, "*openai.realtimeModel"},
		{`{"model":"gpt-4.1-mini","api_key_env":"VOX_TEST_OPENAI_KEY"}`, "*openai.chatModel"},
		{`{"model":"my-proxy-model","api":"realtime","api_key_env":"VOX_TEST_OPENAI_KEY"}`, "*openai.realtimeModel"},
		{`{"api_key_env":"VOX_TEST_OPENAI_KEY"}`, ""},                                 // 没有 model
		{`{"model":"gpt-4.1","api_key_env":"VOX_TEST_OPENAI_KEY_UNSET"}`, ""},         // 环境变量没设
		{`{"model":"gpt-4.1","api":"bogus","api_key_env":"VOX_TEST_OPENAI_KEY"}`, ""}, // 未知协议
		{`{"model":"gpt-4.1","endpoint":"ftp://x","api_key_env":"VOX_TEST_OPENAI_KEY"}`, ""},
	}
	for _, c := range cases {
		m, err := Driver{}.Open(json.RawMessage(c.raw))
		got := ""
		if err == nil {
			got = fmt.Sprintf("%T", m)
		}
		if got != c.want {
			t.Errorf("%s: got %q (err %v), want %q", c.raw, got, err, c.want)
		}
	}
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gpt-realtime-translate","api_key":"k"}`))
	spec := m.(contract.Describer).Spec()
	if spec.Upstream != "openai/gpt-realtime-translate" || spec.AudioIn.Rate != 24000 || spec.AudioOut.Rate != 24000 {
		t.Errorf("spec = %+v", spec)
	}
}

func TestUpstreamPriced(t *testing.T) {
	// Spec.Upstream 要能在目录里查到价：实时对话按 token（[RT] response.done 样例的用量能算出钱），
	// 实时翻译目录按输入音频秒数计价，但上游不报用量（见 translation.go），这里只确认查得到。
	c := catalog.Default()
	rt, ok := c.Lookup("openai", "gpt-realtime-2")
	if !ok || rt.Price == nil {
		t.Fatal("openai/gpt-realtime-2 not in catalog")
	}
	u := contract.Usage{InputTokens: 132, OutputTokens: 121, CacheReadTokens: 64, InputAudioTokens: 13, OutputAudioTokens: 91}
	if cost, err := rt.Price.CostUsage(u); err != nil || cost <= 0 {
		t.Errorf("cost = %v, %v", cost, err)
	}
	if m, ok := c.Lookup("openai", "gpt-realtime-translate"); !ok || m.Price == nil {
		t.Error("openai/gpt-realtime-translate not priced in catalog")
	}
}

// 自定义地址（本机 Ollama / vLLM / 自建兼容服务）：可以不填密钥，这时不发 Authorization 头；Upstream 留空，不冒充 OpenAI。
func TestCustomEndpointWithoutKey(t *testing.T) {
	// 缺省的 OPENAI_API_KEY 设了也不能发给自定义地址。
	t.Setenv("OPENAI_API_KEY", "sk-should-not-leak")
	var gotAuth []string
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Values("Authorization"), r.URL.Path
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"llama3","endpoint":%q}`, srv.URL+"/v1/")))
	if err != nil {
		t.Fatal(err)
	}
	if up := m.(contract.Describer).Spec().Upstream; up != "" {
		t.Errorf("custom endpoint upstream = %q, want empty", up)
	}
	in := make(chan contract.Frame, 1)
	in <- contract.Text("hi")
	close(in)
	if err := m.Run(context.Background(), contract.Call{Mode: contract.Unary, In: in, Out: wsfake.NewSink(), Report: func(contract.Usage) {}}); err != nil {
		t.Fatal(err)
	}
	if len(gotAuth) != 0 || gotPath != "/v1/chat/completions" {
		t.Errorf("auth %v path %q", gotAuth, gotPath)
	}

	// 实时协议同样不带头。
	rm, err := Driver{}.Open(json.RawMessage(`{"model":"gpt-realtime-2","endpoint":"http://127.0.0.1:1/v1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if h := authHeader(rm.(*realtimeModel).key); len(h) != 0 {
		t.Errorf("realtime header = %v", h)
	}
}

func TestOfficialEndpointNeedsKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("VOX_OPENAI_ENDPOINT", "")
	for _, raw := range []string{
		`{"model":"gpt-4.1"}`,
		`{"model":"gpt-4.1","endpoint":"https://api.openai.com/v1"}`,
		`{"model":"gpt-4.1","endpoint":"https://API.openai.com/v1/"}`,
		// 自定义地址但显式指定的环境变量没设：配置写错了，报错。
		`{"model":"llama3","endpoint":"http://127.0.0.1:11434/v1","api_key_env":"VOX_TEST_OPENAI_KEY_UNSET"}`,
	} {
		if _, err := (Driver{}).Open(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: want error", raw)
		}
	}
	m, err := Driver{}.Open(json.RawMessage(`{"model":"gpt-4.1","endpoint":"https://api.openai.com/v1","api_key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	if up := m.(contract.Describer).Spec().Upstream; up != "openai/gpt-4.1" {
		t.Errorf("official upstream = %q", up)
	}
	// 自定义地址给了密钥照样发。
	m, err = Driver{}.Open(json.RawMessage(`{"model":"x","endpoint":"https://proxy.example.com/v1","api_key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	if h := authHeader(m.(*chatModel).key); h.Get("Authorization") != "Bearer k" {
		t.Errorf("header = %v", h)
	}
}

// 渠道：地址、密钥、模型名、接口类型原样拼进配置；兼容服务的模型名看不出接口时靠 api 指定。
func TestChannelConfig(t *testing.T) {
	d := Driver{}
	if info := d.Channel(); len(info.APIs) != 3 || len(info.Models) == 0 || info.KeyEnv != "OPENAI_API_KEY" {
		t.Fatalf("channel %+v", info)
	}
	raw, err := d.ChannelConfig(contract.ChannelModel{Endpoint: "http://127.0.0.1:11434/v1", Model: "my-live", API: apiTranslation})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.(*translationModel); !ok {
		t.Errorf("api=translation 应走实时翻译，实际 %T", m)
	}
	if _, err := d.ChannelConfig(contract.ChannelModel{Model: "x", API: "bogus"}); err == nil {
		t.Error("未知接口类型应报错")
	}
	// 官方地址留空 + 没填密钥：driver 退回读 OPENAI_API_KEY，没有就打不开。
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("VOX_OPENAI_ENDPOINT", "")
	raw, _ = d.ChannelConfig(contract.ChannelModel{Model: "gpt-realtime-translate"})
	if _, err := d.Open(raw); err == nil {
		t.Error("官方地址没有密钥应打不开")
	}
}
