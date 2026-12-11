package gemini

// 转写模型的对照测试：没有 Google 密钥，**不是真测**。发出的 setup / 请求体逐项对照
// live-transcribe.md、transcribe.md 的 WebSockets / REST 例子；回包是按文档字段说明构造的（文档没给原样回包，
// 只有 Interactions 的 parse_output 例子是原文）。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

func TestTranscribeLiveSetupAndCaptions(t *testing.T) {
	// 构造的回包：说话时两条临时识别（整句快照），停顿后一条定稿；第二段只有临时识别，输入结束时由 driver 定稿。
	events := []string{
		`{"serverContent": {"interimInputTranscription": {"text": "Hello"}}}`,
		`{"serverContent": {"interimInputTranscription": {"text": "Hello wor"}}}`,
		`{"serverContent": {"interimInputTranscription": {"text": "Hello wor"}}}`,
		`{"serverContent": {"inputTranscription": {"text": "Hello world.", "languageCode": "en-US"}}}`,
		`{"serverContent": {"interimInputTranscription": {"text": "Second"}}}`,
		`{"usageMetadata": {"promptTokenCount": 50, "responseTokenCount": 4, "promptTokensDetails": [{"modality": "AUDIO", "tokenCount": 50}]}}`,
	}
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": events}), nil)
	s := start(t, cfg(srv, "gemini-transcribe-live-1", "k"), `{"source_language":"en-US","vocabulary":["Kubernetes","BigQuery"],"modality":"text"}`)
	s.out.WaitFor(t, func(f contract.Frame) bool { return strings.Contains(string(f.Data), `"Second"`) })
	for _, f := range audio(5) {
		s.in <- f
	}
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	msgs := srv.Messages()
	var setup map[string]any
	json.Unmarshal(msgs[0], &setup)
	// 指南 Get started / Specific language hint / Custom vocabulary 的 WebSockets 例子
	want := map[string]any{"setup": map[string]any{
		"model":                   "models/gemini-transcribe-live-1",
		"generationConfig":        map[string]any{"responseModalities": []any{"TEXT"}},
		"inputAudioTranscription": map[string]any{"languageCodes": []any{"en-US"}, "customVocabulary": []any{"Kubernetes", "BigQuery"}},
	}}
	if !reflect.DeepEqual(setup, want) {
		t.Errorf("setup:\n got %s", msgs[0])
	}
	if !strings.Contains(string(msgs[1]), `"mimeType":"audio/pcm;rate=16000"`) || !strings.Contains(string(msgs[len(msgs)-1]), `"audioStreamEnd":true`) {
		t.Errorf("audio / end: %s … %s", msgs[1], msgs[len(msgs)-1])
	}
	got := outputs(s)
	wantOut := []string{
		`source src-0 ref= "Hello" final=false`,
		`source src-0 ref= "Hello wor" final=false`,
		`source src-0 ref= "Hello world." final=true`,
		`source src-1 ref= "Second" final=false`,
		`source src-1 ref= "Second" final=true`,
	}
	if !reflect.DeepEqual(got, wantOut) {
		t.Errorf("output:\n got %q\nwant %q", got, wantOut)
	}
	if u := s.usageSnapshot(); len(u) != 1 || u[0].InputAudioTokens != 50 {
		t.Errorf("usage %+v", u)
	}
	if len(s.out.TurnEnds()) != 0 {
		t.Errorf("转写不发 turn_end：%v", s.out.TurnEnds())
	}
}

func TestTranscribeLiveRejects(t *testing.T) {
	long := make([]string, transcribeVocab+1)
	for i := range long {
		long[i] = "w"
	}
	tooMany, _ := json.Marshal(map[string]any{"vocabulary": long})
	m, err := Driver{}.Open(json.RawMessage(`{"model":"gemini-transcribe-live-1","api_key":"k","endpoint":"http://127.0.0.1:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]string{
		`{"diarize":true}`:            "cannot tell speakers apart",
		`{"target_language":"en"}`:    "target_language",
		`{"voice":"Kore"}`:            "voice",
		`{"modality":"audio"}`:        "modality",
		`{"instructions":"be brief"}`: "系统提示",
		string(tooMany):               "at most 1000",
	} {
		err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(params)})
		if !errors.Is(err, contract.ErrBadInput) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", params, err)
		}
	}
	// 非转写模型不收转写参数。
	chat, _ := Driver{}.Open(json.RawMessage(`{"model":"gemini-4-live","api_key":"k","endpoint":"http://127.0.0.1:1"}`))
	if err := chat.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(`{"vocabulary":["x"]}`)}); !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("vocabulary on a chat model: %v", err)
	}
	// 文本输入报错。
	srv := wsfake.New(t, nil, reply(nil), nil)
	s := start(t, cfg(srv, "gemini-transcribe-live-1", "k"), `{}`)
	s.in <- contract.Text("hello")
	if err := s.wait(t); !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("text input: %v", err)
	}
}

func TestTranscribeSpecsAndChannel(t *testing.T) {
	d := Driver{}
	info := d.Channel()
	specs := map[string]contract.Spec{}
	for _, km := range info.Models {
		raw, err := d.ChannelConfig(contract.ChannelModel{APIKey: "k", Model: km.ID})
		if err != nil {
			t.Fatal(err)
		}
		m, err := d.Open(raw)
		if err != nil {
			t.Fatal(err)
		}
		specs[km.ID] = m.(contract.Describer).Spec()
	}
	live, batch, tr := specs["gemini-transcribe-live-1"], specs["gemini-transcribe-1"], specs["gemini-4-live-translate"]
	if live.Transcribe == nil || live.Transcribe.Diarize || live.Transcribe.Vocabulary != 1000 || live.AudioOut != nil ||
		!reflect.DeepEqual(live.Modes, []contract.Mode{contract.Duplex}) || !live.Transcribe.CanLanguage("cmn-Hans-CN") || !live.Transcribe.CanLanguage("") {
		t.Errorf("live: %+v %+v", live, live.Transcribe)
	}
	if batch.Transcribe == nil || !batch.Transcribe.Diarize || !reflect.DeepEqual(batch.Modes, []contract.Mode{contract.Unary}) || batch.AudioIn.Rate != 16000 {
		t.Errorf("batch: %+v %+v", batch, batch.Transcribe)
	}
	if tr.Transcribe != nil || tr.LiveTranslate == nil {
		t.Errorf("翻译模型不声明转写：%+v", tr)
	}
	// 目录里查得到价（supplement.go 补的）。
	c := catalog.Default()
	for _, id := range []string{"gemini-transcribe-live-1", "gemini-transcribe-1"} {
		m, ok := c.Lookup("google", id)
		if !ok || m.Price == nil || m.Kind != catalog.KindASR {
			t.Errorf("google/%s not in catalog", id)
		}
	}
	// 其他转写模型（同一套 schema 的上一代）只声明最基本的能力。
	m, _ := d.Open(json.RawMessage(`{"model":"gemini-3.5-transcribe-live","api_key":"k"}`))
	if sp := m.(contract.Describer).Spec(); sp.Transcribe == nil || sp.Transcribe.Vocabulary != 0 || !sp.Transcribe.AnyLanguage {
		t.Errorf("3.5 live: %+v", sp.Transcribe)
	}
}

func TestTranscribeBatch(t *testing.T) {
	var body map[string]any
	var path, key string
	// transcribe.md「Parsing transcription output」的 REST 回包（原文），加上参考里的 usage 字段。
	resp := `{"id":"interactions/abc123xyz","status":"completed","steps":[{"id":"step_001","type":"model_output","content":[{"type":"text","text":"Hello world","annotations":[` +
		`{"type":"word_info","text":"Hello","speaker":"spk:0","language_code":"en","start_offset":"0.100s","end_offset":"0.400s"},` +
		`{"type":"word_info","text":"world","speaker":"spk:1","language_code":"en","start_offset":"0.500s","end_offset":"0.800s"}]}]}],` +
		`"usage":{"input_tokens_by_modality":[{"modality":"audio","tokens":25}],"total_input_tokens":25,"total_output_tokens":3,"total_thought_tokens":0,"total_tokens":28}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, key = r.URL.Path, r.Header.Get("X-Goog-Api-Key")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		io.WriteString(w, resp)
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(`{"model":"gemini-transcribe-1","api_key":"k","endpoint":"` + srv.URL + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan contract.Frame, 8)
	for _, f := range audio(5) {
		in <- f
	}
	close(in)
	out := wsfake.NewSink()
	var used []contract.Usage
	call := contract.Call{Mode: contract.Unary, In: in, Out: out, Params: json.RawMessage(`{"source_language":"en-US","vocabulary":["Gemini"],"diarize":true}`),
		Report: func(u contract.Usage) { used = append(used, u) }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Run(ctx, call); err != nil {
		t.Fatal(err)
	}
	if path != "/v1beta/interactions" || key != "k" {
		t.Errorf("request %s key=%q", path, key)
	}
	// 指南 REST 例子：input[0] audio + generation_config.transcription_config（language_codes / custom_vocabulary / mode）
	in0 := body["input"].([]any)[0].(map[string]any)
	wav, _ := base64.StdEncoding.DecodeString(in0["data"].(string))
	if body["model"] != "gemini-transcribe-1" || in0["type"] != "audio" || in0["mime_type"] != "audio/wav" || string(wav[:4]) != "RIFF" || len(wav) != 44+3200 || body["store"] != false {
		t.Errorf("body: %v", body)
	}
	tc := body["generation_config"].(map[string]any)["transcription_config"].(map[string]any)
	wantTC := map[string]any{"language_codes": []any{"en-US"}, "custom_vocabulary": []any{"Gemini"},
		"mode": map[string]any{"type": "verbatim", "diarization_mode": "speaker"}}
	if !reflect.DeepEqual(tc, wantTC) {
		t.Errorf("transcription_config: %v", tc)
	}
	var caps []string
	var text string
	for _, f := range out.All() {
		switch {
		case f.Codec == contract.CodecCaption:
			var c contract.Caption
			json.Unmarshal(f.Data, &c)
			caps = append(caps, c.ID+"|"+c.Speaker+"|"+c.Text)
		case f.Kind == contract.KindText:
			text += string(f.Data)
		}
	}
	if text != "Hello world" || !reflect.DeepEqual(caps, []string{"seg-0|spk:0|Hello", "seg-1|spk:1|world"}) {
		t.Errorf("text %q captions %v", text, caps)
	}
	if te := out.TurnEnds(); len(te) != 1 || te[0].Reason != contract.TurnStop {
		t.Errorf("turn ends %v", te)
	}
	if len(used) != 1 || used[0].InputTokens != 25 || used[0].InputAudioTokens != 25 || used[0].OutputTokens != 3 {
		t.Errorf("usage %+v", used)
	}
}

func TestTranscribeBatchErrors(t *testing.T) {
	status, payload := 429, `{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, payload)
	}))
	defer srv.Close()
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gemini-transcribe-1","api_key":"k","endpoint":"` + srv.URL + `"}`))
	run := func(params string) error {
		in := make(chan contract.Frame, 8)
		for _, f := range audio(2) {
			in <- f
		}
		close(in)
		return m.Run(context.Background(), contract.Call{Mode: contract.Unary, In: in, Out: wsfake.NewSink(), Params: json.RawMessage(params), Report: func(contract.Usage) {}})
	}
	var ue *contract.UpstreamError
	if err := run(`{}`); !errors.As(err, &ue) || ue.Class != contract.UpstreamRateLimit {
		t.Errorf("429: %v", err)
	}
	status, payload = 200, `{"status":"failed","steps":[]}`
	if err := run(`{}`); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Errorf("failed status: %v", err)
	}
	if err := run(`{"language":"en"}`); !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("unknown param: %v", err)
	}
	if err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex}); err != contract.ErrUnsupported {
		t.Errorf("duplex: %v", err)
	}
}
