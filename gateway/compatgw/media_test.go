package compatgw

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/openai"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/media/wav"
)

// vocabASR 是声明了语种表和词表上限的整段识别假模型：回 "<样本数> <params>"，好检查映射出来的参数。
type vocabASR struct{}

func (vocabASR) Open(json.RawMessage) (contract.Model, error) { return vocabASR{}, nil }
func (vocabASR) Spec() contract.Spec {
	return contract.Spec{
		Modes: []contract.Mode{contract.Unary}, AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1},
		Transcribe: &contract.Transcribe{Languages: []string{"zh", "en"}, Vocabulary: 2},
	}
}
func (vocabASR) Run(ctx context.Context, c contract.Call) error {
	n := 0
	for f := range c.In {
		n += len(f.Data) / 2
	}
	c.Report(contract.Usage{InputTokens: 7, OutputTokens: 3, InputAudioTokens: 5})
	if err := c.Out.Put(ctx, contract.Text(fmt.Sprintf("%d %s", n, c.Params))); err != nil {
		return err
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

func init() { contract.Register("media-test-vocab", vocabASR{}) }

func mediaServer(t *testing.T) *httptest.Server {
	t.Helper()
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"asr":      {Driver: "echo", Config: json.RawMessage(`{"asr":true}`)},
		"vocab":    {Driver: "media-test-vocab"},
		"tts":      {Driver: "echo", Config: json.RawMessage(`{"tts":true}`)},
		"tts16":    {Driver: "echo", Config: json.RawMessage(`{"tts":true,"audio":{"codec":"pcm16","rate":16000,"channels":1}}`)},
		"img":      {Driver: "echo", Config: json.RawMessage(`{"image":true,"usage":{"input_tokens":10,"input_image_tokens":4,"output_tokens":20}}`)},
		"text":     {Driver: "echo", Config: json.RawMessage(`{"upstream":"x/y"}`)},
		"gem-live": {Driver: "gemini", Config: json.RawMessage(`{"model":"gemini-transcribe-live-1","api_key":"k"}`)},
		"ds-flash": {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-flash","api_key":"k"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gateway.Guard(New(gateway.HeaderResolver(eng, "local"), nil), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	t.Cleanup(srv.Close)
	return srv
}

// upload 发一个转写请求。fields 的键带 [] 时按数组重复发（和 SDK 一样）。
func upload(t *testing.T, srv *httptest.Server, query string, file []byte, fields map[string][]string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, vs := range fields {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	if file != nil {
		fw, _ := mw.CreateFormFile("file", "clip.wav")
		_, _ = fw.Write(file)
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/audio/transcriptions"+query, &body)
	req.Header.Set("Authorization", "Bearer "+rtTok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// stereoWAV 生成 secs 秒、rate Hz 的双声道 WAV。
func stereoWAV(rate int, secs float64) []byte {
	n := int(float64(rate) * secs)
	pcm := make([]byte, 4*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[4*i:], uint16(int16(i%100*50)))
		binary.LittleEndian.PutUint16(pcm[4*i+2:], uint16(int16(-(i % 100 * 50))))
	}
	return wav.Encode(pcm, wav.Format{Rate: rate, Channels: 2})
}

func TestAudioTranscriptions(t *testing.T) {
	srv := mediaServer(t)
	clip := stereoWAV(44100, 1.5)

	// echo 的 asr：44.1 kHz 双声道 → 单声道 → 16 kHz，「识别结果」是时长；没报用量时按音频时长给 duration
	st, b := upload(t, srv, "", clip, map[string][]string{"model": {"asr"}, "language": {"fr"}})
	v := jsonOf(t, b)
	if st != 200 || v["text"] != "audio 1.5s" || v["usage"].(map[string]any)["type"] != "duration" || v["usage"].(map[string]any)["seconds"] != 1.5 {
		t.Fatalf("asr: %d %s", st, b)
	}
	st, b = upload(t, srv, "", clip, map[string][]string{"model": {"asr"}, "response_format": {"text"}})
	if st != 200 || b != "audio 1.5s" {
		t.Fatalf("text format: %d %q", st, b)
	}

	// 参数映射：language → source_language、keywords[] → vocabulary、?params= 叠上；token 用量
	q := "?params=" + url.QueryEscape(`{"diarize":false}`)
	st, b = upload(t, srv, q, stereoWAV(8000, 0.5), map[string][]string{"model": {"vocab"}, "language": {"zh"}, "keywords[]": {"Vox", "百炼"}})
	v = jsonOf(t, b)
	want := `8000 {"diarize":false,"source_language":"zh","vocabulary":["Vox","百炼"]}` // 0.5 s × 16 kHz
	if st != 200 || v["text"] != want {
		t.Fatalf("vocab: %d %s", st, b)
	}
	if u := v["usage"].(map[string]any); u["type"] != "tokens" || u["total_tokens"] != 10.0 {
		t.Fatalf("usage: %v", u)
	}

	rejects := []struct {
		name   string
		status int
		query  string
		file   []byte
		fields map[string][]string
		want   string
	}{
		{"no model", 400, "", clip, map[string][]string{}, "model is required"},
		{"no file", 400, "", nil, map[string][]string{"model": {"asr"}}, "file is required"},
		{"mp3", 400, "", []byte("ID3\x04\x00\x00 fake mp3"), map[string][]string{"model": {"asr"}}, "not a WAV file"},
		{"prompt", 400, "", clip, map[string][]string{"model": {"asr"}, "prompt": {"hi"}}, "prompt is not supported"},
		{"srt", 400, "", clip, map[string][]string{"model": {"asr"}, "response_format": {"srt"}}, "response_format"},
		{"verbose", 400, "", clip, map[string][]string{"model": {"asr"}, "response_format": {"verbose_json"}}, "response_format"},
		{"stream", 400, "", clip, map[string][]string{"model": {"asr"}, "stream": {"true"}}, "streaming"},
		{"temperature", 400, "", clip, map[string][]string{"model": {"asr"}, "temperature": {"0"}}, `temperature\" is not supported`},
		{"timestamps", 400, "", clip, map[string][]string{"model": {"asr"}, "timestamp_granularities[]": {"word"}}, "timestamp_granularities"},
		{"unknown", 400, "", clip, map[string][]string{"model": {"asr"}, "foo": {"1"}}, "unsupported parameter(s): foo"},
		{"keywords unsupported", 400, "", clip, map[string][]string{"model": {"asr"}, "keywords[]": {"x"}}, "does not take custom vocabulary"},
		{"too many keywords", 400, "", clip, map[string][]string{"model": {"vocab"}, "keywords[]": {"a", "b", "c"}}, "at most 2"},
		{"language not in list", 400, "", clip, map[string][]string{"model": {"vocab"}, "language": {"fr"}}, `language \"fr\"`},
		{"params clash", 400, "?params=" + url.QueryEscape(`{"source_language":"en"}`), clip, map[string][]string{"model": {"vocab"}, "language": {"zh"}}, "give it once"},
		{"tts model", 400, "", clip, map[string][]string{"model": {"tts"}}, "not a speech recognition model"},
		{"duplex only", 400, "", clip, map[string][]string{"model": {"gem-live"}}, "/v1/realtime?intent=transcription"},
		{"unknown model", 404, "", clip, map[string][]string{"model": {"nope"}}, "model_not_found"},
	}
	for _, c := range rejects {
		st, b := upload(t, srv, c.query, c.file, c.fields)
		if st != c.status || !strings.Contains(b, c.want) {
			t.Errorf("%s: %d %s", c.name, st, b)
		}
	}
}

func TestAudioSpeech(t *testing.T) {
	srv := mediaServer(t)
	speech := func(body string) (int, http.Header, []byte) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/v1/audio/speech", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rtTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, b
	}
	// echo：每个字 20 ms。「你好」= 40 ms
	st, h, b := speech(`{"model":"tts","input":"你好","voice":"alloy","response_format":"wav"}`)
	s, f, err := wav.Decode(b)
	if st != 200 || h.Get("Content-Type") != "audio/wav" || err != nil || f.Rate != 24000 || len(s) != 960 {
		t.Fatalf("wav: %d %v %+v %d %v", st, h, f, len(s), err)
	}
	// 16 kHz 的模型：wav 保留 16 kHz，pcm 重采样到 24 kHz
	_, _, b = speech(`{"model":"tts16","input":"你好","voice":{"id":"v1"},"response_format":"wav"}`)
	if _, f, _ := wav.Decode(b); f.Rate != 16000 {
		t.Fatalf("tts16 wav rate %d", f.Rate)
	}
	st, h, b = speech(`{"model":"tts16","input":"你好","voice":"alloy","response_format":"pcm","speed":1,"stream_format":"audio"}`)
	if st != 200 || h.Get("Content-Type") != "audio/pcm" || len(b) < 2*900 || len(b) > 2*960 {
		t.Fatalf("pcm: %d %v %d bytes", st, h, len(b))
	}

	rejects := []struct{ name, body, want string }{
		{"no format", `{"model":"tts","input":"x","voice":"a"}`, "response_format is required"},
		{"mp3", `{"model":"tts","input":"x","voice":"a","response_format":"mp3"}`, "no mp3 encoder"},
		{"sse", `{"model":"tts","input":"x","voice":"a","response_format":"wav","stream_format":"sse"}`, "sse"},
		{"no input", `{"model":"tts","input":" ","voice":"a","response_format":"wav"}`, "input is required"},
		{"unknown", `{"model":"tts","input":"x","response_format":"wav","foo":1}`, "unsupported parameter(s): foo"},
		{"bad voice", `{"model":"tts","input":"x","voice":{"name":"a"},"response_format":"wav"}`, "voice must be"},
		// echo 不收 speed / instructions：交给 driver，由 driver 明确报错
		{"speed", `{"model":"tts","input":"x","voice":"a","speed":1.5,"response_format":"wav"}`, "speed"},
		{"instructions", `{"model":"tts","input":"x","voice":"a","instructions":"calm","response_format":"wav"}`, "instructions"},
		{"not tts", `{"model":"text","input":"x","voice":"a","response_format":"wav"}`, "does not declare audio output"},
		{"asr model", `{"model":"asr","input":"x","voice":"a","response_format":"wav"}`, "does not declare audio output"},
	}
	for _, c := range rejects {
		if st, _, b := speech(c.body); st != 400 || !strings.Contains(string(b), c.want) {
			t.Errorf("%s: %d %s", c.name, st, b)
		}
	}
	// ?params= 里的统一参数交给 driver；和 voice 重名报错
	req, _ := http.NewRequest("POST", srv.URL+"/v1/audio/speech?params="+url.QueryEscape(`{"language":"zh","voice":"b"}`),
		strings.NewReader(`{"model":"tts","input":"x","voice":"a","response_format":"wav"}`))
	req.Header.Set("Authorization", "Bearer "+rtTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("voice clash: %d", resp.StatusCode)
	}
}

func TestImagesGenerations(t *testing.T) {
	srv := mediaServer(t)
	st, b := post(t, srv, "/v1/images/generations", `{"model":"img","prompt":"a cat","n":2,"size":"32x16","quality":"auto","response_format":"b64_json","user":"u"}`)
	v := jsonOf(t, b)
	data, _ := v["data"].([]any)
	if st != 200 || len(data) != 2 || v["output_format"] != "png" {
		t.Fatalf("generate: %d %s", st, b)
	}
	raw, _ := base64.StdEncoding.DecodeString(data[0].(map[string]any)["b64_json"].(string))
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" || cfg.Width != 32 || cfg.Height != 16 {
		t.Fatalf("image: %v %s %+v", err, format, cfg)
	}
	u := v["usage"].(map[string]any)
	if u["total_tokens"] != 30.0 || u["input_tokens_details"].(map[string]any)["text_tokens"] != 6.0 {
		t.Fatalf("usage: %v", u)
	}
	st, b = post(t, srv, "/v1/images/generations", `{"model":"img","prompt":"a cat","output_format":"jpeg"}`)
	if v := jsonOf(t, b); st != 200 || v["output_format"] != "jpeg" {
		t.Fatalf("jpeg: %d %s", st, b)
	}

	rejects := []struct{ name, body, want string }{
		{"url", `{"model":"img","prompt":"x","response_format":"url"}`, "url is not supported"},
		{"stream", `{"model":"img","prompt":"x","stream":true}`, "stream is not supported"},
		{"bad size", `{"model":"img","prompt":"x","size":"big"}`, "size must be"},
		{"no prompt", `{"model":"img","prompt":""}`, "prompt is required"},
		{"unknown", `{"model":"img","prompt":"x","svg":{}}`, "unsupported parameter(s): svg"},
		// echo 不收 quality / webp：交给 driver，由 driver 明确报错
		{"quality", `{"model":"img","prompt":"x","quality":"high"}`, "quality"},
		{"webp", `{"model":"img","prompt":"x","output_format":"webp"}`, "webp"},
		{"too many", `{"model":"img","prompt":"x","n":9}`, "n must be"},
		{"not image", `{"model":"tts","prompt":"x"}`, "does not declare image output"},
		{"no spec", `{"model":"text","prompt":"x"}`, "does not declare image output"},
	}
	for _, c := range rejects {
		if st, b := post(t, srv, "/v1/images/generations", c.body); st != 400 || !strings.Contains(b, c.want) {
			t.Errorf("%s: %d %s", c.name, st, b)
		}
	}
}

// TestModelsDescription：/v1/models 带描述和收发的帧大类；合成语音、生图模型不进 Anthropic 列表。
func TestModelsDescription(t *testing.T) {
	srv := mediaServer(t)
	get := func(anthropic bool) map[string]map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+rtTok)
		if anthropic {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&v)
		out := map[string]map[string]any{}
		for _, m := range v.Data {
			out[m["id"].(string)] = m
		}
		return out
	}
	all := get(false)
	if d, _ := all["ds-flash"]["description"].(string); !strings.Contains(d, "通义千问 Flash") {
		t.Errorf("ds-flash description: %q", d)
	}
	if fmt.Sprint(all["tts"]["output_kinds"]) != "[audio]" || fmt.Sprint(all["img"]["output_kinds"]) != "[image]" || fmt.Sprint(all["asr"]["input_kinds"]) != "[audio]" {
		t.Errorf("kinds: tts %v img %v asr %v", all["tts"]["output_kinds"], all["img"]["output_kinds"], all["asr"]["input_kinds"])
	}
	if all["tts"]["description"] == nil || all["vocab"]["description"] != nil {
		t.Errorf("description: tts %v vocab %v", all["tts"]["description"], all["vocab"]["description"])
	}
	anth := get(true)
	for _, id := range []string{"tts", "img", "asr"} {
		if anth[id] != nil {
			t.Errorf("anthropic list should not have %s", id)
		}
	}
	if anth["text"] == nil || anth["ds-flash"] == nil {
		t.Errorf("anthropic list misses text models: %v", anth)
	}
}

// TestKnownModelDescriptions：每家内置模板里的模型都写了描述，打开后 Spec.Description 就是同一句（描述只写一处）。
func TestKnownModelDescriptions(t *testing.T) {
	chs := contract.Channelers()
	if len(chs) < 3 {
		t.Fatalf("channelers: %v", chs)
	}
	for _, ch := range chs {
		for _, km := range ch.Channel().Models {
			if km.Description == "" {
				t.Errorf("%s/%s: no description", ch.Driver, km.ID)
				continue
			}
			cfg, err := ch.ChannelConfig(contract.ChannelModel{Model: km.ID, APIKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			d, _ := contract.Lookup(ch.Driver)
			m, err := d.Open(cfg)
			if err != nil {
				t.Fatalf("%s/%s: %v", ch.Driver, km.ID, err)
			}
			if got := m.(contract.Describer).Spec().Description; got != km.Description {
				t.Errorf("%s/%s: spec description %q", ch.Driver, km.ID, got)
			}
		}
	}
}
