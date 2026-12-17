package dashscope

// 识别的测试：driver 连本地假服务器，检查它发出的请求和官方 SDK / 文档的形状一致，再用文档里的响应样例回放。
// 这些单测本身不是真测：假服务器只回放文档样例，不模拟上游行为。真测过的只有 qwen-audio-3.1-asr-flash
// （gateway/compatgw/live_dashscope_test.go，默认跳过），其余见 asr.go 文件头。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

func TestASRStyle(t *testing.T) {
	for model, want := range map[string]string{
		"qwen3-asr-flash":                    asrOpenAI,
		"qwen3-asr-flash-2025-09-08":         asrOpenAI,
		"qwen-audio-3.1-asr-flash":           asrDashScope,
		"qwen-audio-3.1-asr-flash-streaming": asrWS,
		"qwen-audio-3.1-asr-flash-message":   asrWS,
		"paraformer-realtime-v2":             asrWS,
		"fun-asr-realtime":                   asrWS,
		"qwen3-asr-flash-realtime":           asrRealtime,
		"qwen3-asr-flash-filetrans":          asrFiletrans,
		"qwen-audio-3.1-asr-flash-filetrans": asrFiletrans,
	} {
		got, err := asrStyle(model, "")
		if err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", model, got, err, want)
		}
	}
	if _, err := asrStyle("fun-asr", ""); err == nil {
		t.Error("ambiguous model name must ask for asr_api")
	}
	if got, err := asrStyle("fun-asr", "filetrans"); err != nil || got != asrFiletrans {
		t.Errorf("forced: %q %v", got, err)
	}
	if _, err := asrStyle("qwen3-asr-flash", "grpc"); err == nil {
		t.Error("unknown asr_api must be rejected")
	}
	if _, err := (Driver{}).Open(json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","api_key":"k","asr_api":"ws"}`)); err == nil {
		t.Error("asr_api on livetranslate must be rejected")
	}
	m, err := (Driver{}).Open(json.RawMessage(`{"model":"qwen3-asr-flash-realtime","api_key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	spec := m.(contract.Describer).Spec()
	if len(spec.Modes) != 2 || spec.AudioIn == nil || spec.AudioIn.Rate != 16000 || spec.AudioOut != nil {
		t.Fatalf("spec %+v", spec)
	}
}

func TestASRParams(t *testing.T) {
	if _, err := parseASRParams(json.RawMessage(`{"langauge":"zh"}`)); err == nil {
		t.Error("misspelt param must be rejected")
	}
	p, err := parseASRParams(json.RawMessage(`{"source_language":"en"}`))
	if err != nil || p.Language != "en" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := parseASRParams(json.RawMessage(`{"language":"zh","source_language":"en"}`)); err == nil {
		t.Error("conflicting language must be rejected")
	}
}

// pcmCall 造一次调用：给 n 毫秒 16 kHz 静音，输入随即关闭。
func pcmCall(mode contract.Mode, params string, ms int) (contract.Call, *wsfake.Sink, *[]contract.Usage) {
	in := make(chan contract.Frame, 64)
	for i := 0; i < ms/100; i++ {
		in <- contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 3200)}
	}
	close(in)
	sink := wsfake.NewSink()
	var used []contract.Usage
	c := contract.Call{Mode: mode, In: in, Out: sink, Report: func(u contract.Usage) { used = append(used, u) }}
	if params != "" {
		c.Params = json.RawMessage(params)
	}
	return c, sink, &used
}

func onlyText(t *testing.T, s *wsfake.Sink) string {
	t.Helper()
	var text string
	var ends int
	for _, f := range s.All() {
		switch {
		case f.Kind == contract.KindText && f.Codec == contract.CodecText:
			text += string(f.Data)
		case f.IsControl(contract.CtlTurnEnd):
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("want one turn_end, frames %v", s.All())
	}
	return text
}

func asrFor(t *testing.T, model, endpoint string) *asrModel {
	t.Helper()
	m, err := newASRModel(config{Model: model, Endpoint: endpoint}, "sk-test")
	if err != nil {
		t.Fatal(err)
	}
	return m.(*asrModel)
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		t.Errorf("body: %v", err)
	}
	return v
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

func checkWAV(t *testing.T, url any, ms int) {
	t.Helper()
	s, _ := url.(string)
	b64, ok := strings.CutPrefix(s, "data:audio/wav;base64,")
	if !ok {
		t.Fatalf("not a wav data URL: %.40q", s)
	}
	wav, _ := base64.StdEncoding.DecodeString(b64)
	if string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || len(wav) != 44+ms*32 {
		t.Fatalf("wav header/len wrong: %d", len(wav))
	}
}

func TestASRCompatible(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compatible-mode/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		b := decodeBody(t, r)
		if b["model"] != "qwen3-asr-flash" || b["stream"] != false || dig(b, "messages", 0, "content", 0, "type") != "input_audio" ||
			dig(b, "asr_options", "language") != "zh" || dig(b, "asr_options", "enable_itn") != true {
			t.Errorf("body %v", b)
		}
		checkWAV(t, dig(b, "messages", 0, "content", 0, "input_audio", "data"), 300)
		// 文档「Qwen-ASR API 参考」OpenAI 兼容非流式响应的形状（content 是字符串）
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","index":0,"message":{"annotations":[{"emotion":"neutral","language":"zh","type":"audio_info"}],"content":"欢迎使用阿里云。","role":"assistant"}}],"object":"chat.completion","usage":{"completion_tokens":12,"prompt_tokens":42,"prompt_tokens_details":{"audio_tokens":42,"text_tokens":0},"total_tokens":54}}`)
	}))
	defer srv.Close()
	c, sink, used := pcmCall(contract.Unary, `{"language":"zh","enable_itn":true}`, 300)
	if err := asrFor(t, "qwen3-asr-flash", srv.URL).Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := onlyText(t, sink); got != "欢迎使用阿里云。" {
		t.Fatalf("text %q", got)
	}
	if len(*used) != 1 || (*used)[0].InputTokens != 42 || (*used)[0].OutputTokens != 12 {
		t.Fatalf("usage %+v", *used)
	}
}

func TestASRMultimodal(t *testing.T) {
	var model string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/services/aigc/multimodal-generation/generation" || r.Header.Get("X-DashScope-SSE") != "disable" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		b := decodeBody(t, r)
		if strings.HasPrefix(model, "qwen3-asr") {
			// 文档：content [{"audio": …}] + parameters.asr_options
			checkWAV(t, dig(b, "input", "messages", 0, "content", 0, "audio"), 200)
			if dig(b, "parameters", "asr_options", "language") != "en" || dig(b, "parameters", "format") != nil {
				t.Errorf("qwen3 body %v", b)
			}
			io.WriteString(w, `{"output":{"choices":[{"finish_reason":"stop","message":{"annotations":[{"language":"en","type":"audio_info"}],"content":[{"text":"Welcome to Alibaba Cloud."}],"role":"assistant"}}]},"usage":{"input_tokens_details":{"audio_tokens":20},"output_tokens":6,"input_tokens":20},"request_id":"r"}`)
			return
		}
		// SDK examples/01_atomic_capabilities/audio/asr_http_stream.py：input_audio + format/sample_rate（字符串）
		checkWAV(t, dig(b, "input", "messages", 0, "content", 0, "input_audio", "data"), 200)
		if dig(b, "parameters", "format") != "wav" || dig(b, "parameters", "sample_rate") != "16000" || dig(b, "parameters", "asr_options") != nil {
			t.Errorf("qwen-audio body %v", b)
		}
		// Qwen-Audio-ASR HTTP API 文档：language_hints、vocabulary（词 → 权重）、speaker_diarization_enabled
		if dig(b, "parameters", "speaker_diarization_enabled") == true {
			if dig(b, "parameters", "vocabulary", "洛柯") != 4.0 || dig(b, "parameters", "language_hints") != nil {
				t.Errorf("diarize body %v", b)
			}
			// 文档「说话人分离」响应样例（节选，去掉 words）
			io.WriteString(w, `{"output":{"sentence":{"sentence_id":2,"text":"好。","speaker_id":1,"sentence_end":true},"text":"你好。好。","sentences":[{"sentence_id":1,"text":"你好。","speaker_id":0,"sentence_end":true},{"sentence_id":2,"text":"好。","speaker_id":1,"sentence_end":true}]},"usage":{"duration":6,"input_tokens":78,"output_tokens":31,"total_tokens":109},"request_id":"r"}`)
			return
		}
		if dig(b, "parameters", "language_hints", 0) != "zh" {
			t.Errorf("language_hints %v", b)
		}
		io.WriteString(w, `{"output":{"text":"你好"},"usage":{"seconds":0.2},"request_id":"r"}`)
	}))
	defer srv.Close()

	model = "qwen3-asr-flash"
	m := asrFor(t, model, srv.URL)
	m.style = asrDashScope // qwen3-asr-flash 两种接口都能走，这里强制原生接口
	c, sink, used := pcmCall(contract.Unary, `{"language":"en"}`, 200)
	if err := m.Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := onlyText(t, sink); got != "Welcome to Alibaba Cloud." || (*used)[0].InputAudioTokens != 20 {
		t.Fatalf("text %q usage %+v", got, *used)
	}

	model = "qwen-audio-3.1-asr-flash"
	c, sink, used = pcmCall(contract.Unary, `{"source_language":"zh"}`, 200)
	if err := asrFor(t, model, srv.URL).Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := onlyText(t, sink); got != "你好" || (*used)[0].InputAudioSeconds != 0.2 {
		t.Fatalf("text %q usage %+v", got, *used)
	}

	// 说话人分离：每句一条带 Speaker 的定稿字幕，全文照旧一个文本帧。
	c, sink, used = pcmCall(contract.Unary, `{"diarize":true,"vocabulary":["洛柯"]}`, 200)
	if err := asrFor(t, model, srv.URL).Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if got := onlyText(t, sink); got != "你好。好。" || (*used)[0].InputTokens != 78 || (*used)[0].InputAudioSeconds != 6 {
		t.Fatalf("text %q usage %+v", got, *used)
	}
	var speakers []string
	for _, f := range sink.All() {
		if f.Codec == contract.CodecCaption {
			var cp contract.Caption
			json.Unmarshal(f.Data, &cp)
			if !cp.Final || cp.Role != contract.CaptionSource {
				t.Errorf("caption %+v", cp)
			}
			speakers = append(speakers, cp.ID+":"+cp.Speaker+":"+cp.Text)
		}
	}
	if strings.Join(speakers, "|") != "s1:0:你好。|s2:1:好。" {
		t.Fatalf("diarized captions %v", speakers)
	}
}

// 不支持的识别参数一律报错：词表超限、模型不会分说话人、分说话人时还给语种、qwen-audio 不收 enable_itn。
func TestASRParamsByAbility(t *testing.T) {
	long := make([]string, qwenAudioVocab+1)
	for i := range long {
		long[i] = "w" + strconv.Itoa(i)
	}
	tooMany, _ := json.Marshal(map[string]any{"vocabulary": long})
	for _, c := range []struct{ model, params, want string }{
		{"qwen-audio-3.1-asr-flash", string(tooMany), "at most 2000"},
		{"qwen-audio-3.1-asr-flash", `{"vocabulary":[" "]}`, "empty vocabulary"},
		{"qwen-audio-3.1-asr-flash", `{"diarize":true,"source_language":"zh"}`, "ignores the language"},
		{"qwen-audio-3.1-asr-flash", `{"enable_itn":true}`, "enable_itn"},
		{"qwen-audio-3.1-asr-flash-streaming", `{"diarize":true}`, "cannot tell speakers apart"},
		{"qwen3-asr-flash", `{"vocabulary":["x"]}`, "does not take a vocabulary"},
	} {
		call, _, _ := pcmCall(contract.Unary, c.params, 100)
		err := asrFor(t, c.model, "http://127.0.0.1:1").Run(context.Background(), call)
		if err == nil || !errors.Is(err, contract.ErrBadInput) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v", c.model, c.params, err)
		}
	}
}

func TestASRFiletrans(t *testing.T) {
	var srv *httptest.Server
	polls := 0
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/uploads":
			if r.URL.Query().Get("action") != "getPolicy" || r.URL.Query().Get("model") != "qwen3-asr-flash-filetrans" || r.Header.Get("Authorization") == "" {
				t.Errorf("policy request %v", r.URL)
			}
			// 字段名照 SDK upload_local_file 读取的那些
			io.WriteString(w, `{"data":{"upload_host":"`+srv.URL+`/oss","upload_dir":"dashscope-instant/abc","oss_access_key_id":"AK","signature":"SIG","policy":"POL","x_oss_object_acl":"private","x_oss_forbid_overwrite":"true"}}`)
		case r.URL.Path == "/oss":
			if r.Header.Get("Authorization") != "" {
				t.Error("OSS upload must not carry the API key")
			}
			mr, err := r.MultipartReader()
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				names = append(names, p.FormName())
				if p.FormName() == "key" {
					k, _ := io.ReadAll(p)
					if !strings.HasPrefix(string(k), "dashscope-instant/abc/vox-") {
						t.Errorf("key %s", k)
					}
				}
			}
			if len(names) == 0 || names[len(names)-1] != "file" {
				t.Errorf("file must be the last form field: %v", names)
			}
		case r.URL.Path == "/api/v1/services/audio/asr/transcription":
			if r.Header.Get("X-DashScope-Async") != "enable" || r.Header.Get("X-DashScope-OssResourceResolve") != "enable" {
				t.Errorf("headers %v", r.Header)
			}
			b := decodeBody(t, r)
			ref, _ := dig(b, "input", "file_url").(string)
			if !strings.HasPrefix(ref, "oss://dashscope-instant/abc/vox-") || dig(b, "parameters", "language") != "zh" {
				t.Errorf("body %v", b)
			}
			io.WriteString(w, `{"request_id":"r","output":{"task_id":"t-1","task_status":"PENDING"}}`)
		case r.URL.Path == "/api/v1/tasks/t-1":
			polls++
			if polls == 1 {
				io.WriteString(w, `{"output":{"task_id":"t-1","task_status":"RUNNING"}}`)
				return
			}
			// 文档：成功后 output.result.transcription_url，usage.seconds
			io.WriteString(w, `{"output":{"task_id":"t-1","task_status":"SUCCEEDED","result":{"transcription_url":"`+srv.URL+`/result.json"}},"usage":{"seconds":3}}`)
		case r.URL.Path == "/result.json":
			if r.Header.Get("Authorization") != "" {
				t.Error("signed result URL must be fetched without the API key")
			}
			io.WriteString(w, `{"file_url":"oss://x","audio_info":{"format":"wav","sample_rate":16000},"transcripts":[{"channel_id":0,"text":"今天天气不错。","sentences":[]}]}`)
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, sink, used := pcmCall(contract.Unary, `{"language":"zh"}`, 100)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := asrFor(t, "qwen3-asr-flash-filetrans", srv.URL).Run(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := onlyText(t, sink); got != "今天天气不错。" || (*used)[0].InputAudioSeconds != 3 {
		t.Fatalf("text %q usage %+v", got, *used)
	}
}

func TestASRRunTask(t *testing.T) {
	// 服务端事件形状：文档「Interaction flow」和 SDK Recognition 解析的 payload.output.sentence
	reply := func(msg map[string]any) []string {
		switch dig(msg, "header", "action") {
		case "run-task":
			return []string{`{"header":{"event":"task-started","task_id":"x"},"payload":{}}`}
		case "finish-task":
			return []string{
				`{"header":{"event":"result-generated","task_id":"x"},"payload":{"output":{"sentence":{"sentence_id":1,"begin_time":0,"text":"今天","sentence_end":false}}}}`,
				`{"header":{"event":"result-generated","task_id":"x"},"payload":{"output":{"sentence":{"sentence_id":1,"begin_time":0,"text":"今天天气不错。","sentence_end":true}},"usage":{"duration":1}}}`,
				`{"header":{"event":"task-finished","task_id":"x"},"payload":{"output":{}}}`,
			}
		}
		return nil
	}
	for _, mode := range []contract.Mode{contract.Duplex, contract.Unary} {
		fake := wsfake.New(t, nil, reply, nil)
		c, sink, used := pcmCall(mode, `{"language":"zh"}`, 300)
		if err := asrFor(t, "qwen-audio-3.1-asr-flash-streaming", fake.URL).Run(context.Background(), c); err != nil {
			t.Fatal(err)
		}
		if fake.Path() != "/api-ws/v1/inference" || fake.Header().Get("Authorization") != "Bearer sk-test" {
			t.Fatalf("handshake %s %v", fake.Path(), fake.Header())
		}
		msgs := fake.Messages()
		var run map[string]any
		json.Unmarshal(msgs[0], &run)
		if dig(run, "header", "streaming") != "duplex" || dig(run, "payload", "task_group") != "audio" || dig(run, "payload", "task") != "asr" ||
			dig(run, "payload", "function") != "recognition" || dig(run, "payload", "parameters", "format") != "pcm" ||
			dig(run, "payload", "parameters", "sample_rate") != float64(16000) || dig(run, "payload", "parameters", "language_hints", 0) != "zh" {
			t.Fatalf("run-task %s", msgs[0])
		}
		if len(msgs) != 1+3+1 || len(msgs[1]) != 3200 { // run-task、3 段二进制音频、finish-task
			t.Fatalf("messages %d", len(msgs))
		}
		var fin map[string]any
		json.Unmarshal(msgs[4], &fin)
		if dig(fin, "header", "action") != "finish-task" || dig(fin, "header", "task_id") != dig(run, "header", "task_id") {
			t.Fatalf("finish-task %s", msgs[4])
		}
		if len(*used) != 1 || (*used)[0].InputAudioSeconds != 1 {
			t.Fatalf("usage %+v", *used)
		}
		if mode == contract.Unary {
			if got := onlyText(t, sink); got != "今天天气不错。" {
				t.Fatalf("text %q", got)
			}
			continue
		}
		caps := sink.Captions()
		if len(caps) != 2 || caps[0].Final || caps[0].Text != "今天" || !caps[1].Final || caps[1].ID != caps[0].ID || caps[1].Role != contract.CaptionSource {
			t.Fatalf("captions %+v", caps)
		}
		if !sink.All()[0].IsControl(contract.CtlReady) {
			t.Fatalf("first frame should be ready: %v", sink.All()[0])
		}
	}
}

func TestASRRealtime(t *testing.T) {
	// 服务端事件形状：文档「Qwen-ASR-Realtime 服务端事件」
	greeting := []string{`{"event_id":"e0","type":"session.created","session":{"id":"sess_1","object":"realtime.session","model":"qwen3-asr-flash-realtime"}}`}
	reply := func(msg map[string]any) []string {
		switch msg["type"] {
		case "session.update":
			return []string{`{"event_id":"e1","type":"session.updated","session":{}}`}
		case "session.finish":
			return []string{
				`{"event_id":"e2","type":"conversation.item.input_audio_transcription.text","item_id":"item_1","content_index":0,"language":"zh","emotion":"neutral","text":"今天","stash":"天气"}`,
				`{"event_id":"e3","type":"conversation.item.input_audio_transcription.completed","item_id":"item_1","content_index":0,"language":"zh","emotion":"neutral","transcript":"今天天气不错。"}`,
				`{"event_id":"e4","type":"session.finished"}`,
			}
		}
		return nil
	}
	fake := wsfake.New(t, greeting, reply, nil)
	c, sink, _ := pcmCall(contract.Duplex, `{"language":"zh"}`, 200)
	if err := asrFor(t, "qwen3-asr-flash-realtime", fake.URL).Run(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if fake.Path() != "/api-ws/v1/realtime?model=qwen3-asr-flash-realtime" {
		t.Fatalf("path %s", fake.Path())
	}
	msgs := fake.Messages()
	types := []string{}
	for _, raw := range msgs {
		var m map[string]any
		json.Unmarshal(raw, &m)
		if m["event_id"] == nil {
			t.Errorf("event_id is required: %s", raw)
		}
		types = append(types, m["type"].(string))
		if m["type"] == "session.update" && (dig(m, "session", "input_audio_format") != "pcm" ||
			dig(m, "session", "sample_rate") != float64(16000) || dig(m, "session", "input_audio_transcription", "language") != "zh") {
			t.Errorf("session.update %s", raw)
		}
	}
	if strings.Join(types, ",") != "session.update,input_audio_buffer.append,input_audio_buffer.append,session.finish" {
		t.Fatalf("client events %v", types)
	}
	caps := sink.Captions()
	if len(caps) != 2 || caps[0].Text != "今天天气" || caps[0].Final || caps[1].Text != "今天天气不错。" || !caps[1].Final {
		t.Fatalf("captions %+v", caps)
	}
}

func TestASRBadInput(t *testing.T) {
	m := asrFor(t, "qwen3-asr-flash", "http://127.0.0.1:1")
	in := make(chan contract.Frame, 1)
	in <- contract.Text("hello")
	close(in)
	err := m.Run(context.Background(), contract.Call{Mode: contract.Unary, In: in, Out: wsfake.NewSink(), Report: func(contract.Usage) {}})
	if err == nil || !strings.Contains(err.Error(), "audio only") {
		t.Fatalf("text input must be rejected: %v", err)
	}
	if err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex}); err != contract.ErrUnsupported {
		t.Fatalf("duplex on a whole-clip API: %v", err)
	}
	c, _, _ := pcmCall(contract.Duplex, `{"enable_itn":true}`, 100)
	if err := asrFor(t, "qwen3-asr-flash-realtime", "http://127.0.0.1:1").Run(context.Background(), c); err == nil {
		t.Fatal("enable_itn on realtime must be rejected")
	}
}

// 2026-12-17 真测：只有正弦音的录音，服务回 HTTP 400 和这个错误码，不是空文字。
func TestASRNoWordsIsEmptyText(t *testing.T) {
	reply := `{"request_id":"r","code":"CLIENT_ERROR","message":"ASR_RESPONSE_HAVE_NO_WORDS"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, reply)
	}))
	defer srv.Close()
	c, sink, _ := pcmCall(contract.Unary, `{}`, 200)
	if err := asrFor(t, "qwen-audio-3.1-asr-flash", srv.URL).Run(context.Background(), c); err != nil {
		t.Fatal("没人说话不应算失败", err)
	}
	if got := onlyText(t, sink); got != "" {
		t.Fatalf("应为空文字，实际 %q", got)
	}
	reply = `{"request_id":"r","code":"CLIENT_ERROR","message":"OTHER"}`
	c, _, _ = pcmCall(contract.Unary, `{}`, 200)
	if err := asrFor(t, "qwen-audio-3.1-asr-flash", srv.URL).Run(context.Background(), c); err == nil {
		t.Fatal("其他错误仍应报出来")
	}
}
