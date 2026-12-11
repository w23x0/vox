package compatgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/gemini"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
)

// unaryASR 是只做整段识别的假模型：收完音频回 "<字节数> bytes <params>"；params 里有 "fail" 时用 turn_end 报错。
type unaryASR struct{}

func (unaryASR) Open(json.RawMessage) (contract.Model, error) { return unaryASR{}, nil }
func (unaryASR) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary}, AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}}
}
func (unaryASR) Run(ctx context.Context, c contract.Call) error {
	n := 0
	for f := range c.In {
		n += len(f.Data)
	}
	c.Report(contract.Usage{InputTokens: 7, OutputTokens: 3, InputAudioTokens: 5})
	if strings.Contains(string(c.Params), "fail") {
		return c.Out.Put(ctx, contract.TurnEnd{Reason: contract.TurnError, Code: "bad_audio", Message: "cannot hear"}.Frame())
	}
	if err := c.Out.Put(ctx, contract.Text(fmt.Sprintf("%d bytes %s", n, c.Params))); err != nil {
		return err
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

func init() { contract.Register("tx-test-unary", unaryASR{}) }

func txServer(t *testing.T) string {
	t.Helper()
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"asr":   {Driver: "echo", Config: json.RawMessage(`{"asr":true}`)},
		"whole": {Driver: "tx-test-unary"},
		"capt":  {Driver: "rt-test-captions"},
		"text":  {Driver: "test-text-only"},
	}}); err != nil {
		t.Fatal(err)
	}
	s := &server{resolve: gateway.HeaderResolver(eng, "local"), rtIdle: time.Second, rtFirstWait: time.Second}
	srv := httptest.NewServer(gateway.Guard(s.mux(), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime?intent=transcription"
}

func txDial(t *testing.T, url string) (*rtClient, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(rtReadLimit)
	t.Cleanup(func() { c.CloseNow() })
	cl := &rtClient{t, c}
	ev := cl.next()
	s, _ := ev["session"].(map[string]any)
	if ev["type"] != "session.created" || s["type"] != "transcription" || s["object"] != "realtime.transcription_session" {
		t.Fatalf("first event: %v", ev)
	}
	return cl, s
}

func inputOf(s map[string]any) map[string]any {
	return s["audio"].(map[string]any)["input"].(map[string]any)
}

func appendEv(pcm []byte) string {
	return `{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(pcm) + `"}`
}

// TestTranscriptionVAD：能 Duplex 的 profile 默认 server_vad；模型断出的每一句变成 committed + 条目 + 增量 + completed。
func TestTranscriptionVAD(t *testing.T) {
	cl, s := txDial(t, txServer(t)+"&model=asr")
	in := inputOf(s)
	if td, _ := in["turn_detection"].(map[string]any); td["type"] != "server_vad" || in["transcription"].(map[string]any)["model"] != "asr" {
		t.Fatalf("session: %v", s)
	}
	cl.send(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"asr","language":"zh","prompt":""}}}}}`)
	if ev := cl.next(); ev["type"] != "session.updated" || inputOf(ev["session"].(map[string]any))["transcription"].(map[string]any)["language"] != "zh" {
		t.Fatalf("session.updated: %v", ev)
	}
	pcm := tone(rtRate * 3 / 2) // 1.5 秒
	for off := 0; off < len(pcm); off += 9600 {
		cl.send(appendEv(pcm[off:min(off+9600, len(pcm))]))
	}
	// 开始送音频后不能再换语种；commit 在 VAD 模式下不支持。
	cl.send(`{"type":"session.update","event_id":"u2","session":{"type":"transcription","audio":{"input":{"transcription":{"language":"en"}}}}}`)
	cl.send(`{"type":"input_audio_buffer.commit","event_id":"c1"}`)
	evs := cl.until("conversation.item.input_audio_transcription.completed")
	// u2、c1 的 error 由读客户端事件的那条路直接回，识别结果从会话那条路出来，两条路互不等待：
	// 机器忙时 error 可能排在 committed 前面或夹在中间（以前偶发失败就是这个）。顺序只查识别事件。
	var got []string
	var item string
	var errs []string
	for _, ev := range evs {
		switch ev["type"] {
		case "input_audio_buffer.committed":
			item = ev["item_id"].(string)
		case "error":
			e := ev["error"].(map[string]any)
			errs = append(errs, fmt.Sprint(e["event_id"], ":", e["code"]))
			continue
		}
		got = append(got, ev["type"].(string))
	}
	done := evs[len(evs)-1]
	if item == "" || done["item_id"] != item || len(got) < 3 || got[0] != "input_audio_buffer.committed" || got[1] != "conversation.item.added" || got[2] != "conversation.item.done" {
		t.Fatalf("events: %v", got)
	}
	tr := done["transcript"].(string)
	if !strings.HasSuffix(tr, "1.0s") || joined(evs, "conversation.item.input_audio_transcription.delta", "delta") != tr {
		t.Fatalf("transcript %q, deltas %q", tr, joined(evs, "conversation.item.input_audio_transcription.delta", "delta"))
	}
	if u := done["usage"].(map[string]any); u["type"] != "duration" || u["seconds"].(float64) < 0.9 || u["seconds"].(float64) > 1.6 { // 没报用量时按上次 completed 以来送进去的音频算，可能含下一句的开头
		t.Fatalf("usage: %v", u)
	}
	// 两个 error 可能在 completed 之前、中间或之后到。
	for len(errs) < 2 {
		ev := cl.next()
		if ev["type"] == "error" {
			e := ev["error"].(map[string]any)
			errs = append(errs, fmt.Sprint(e["event_id"], ":", e["code"]))
		}
	}
	if !strings.Contains(strings.Join(errs, ","), "u2:unsupported_parameter") || !strings.Contains(strings.Join(errs, ","), "c1:unsupported_event") {
		t.Fatalf("errors: %v", errs)
	}
}

// TestTranscriptionManual：只能 Unary 的 profile 默认手动；model 用 session.update 选；commit 一段识别一段，带 token 用量。
func TestTranscriptionManual(t *testing.T) {
	cl, s := txDial(t, txServer(t)+`&params={"x":1}`)
	if inputOf(s)["transcription"].(map[string]any)["model"] != nil {
		t.Fatalf("session: %v", s)
	}
	cl.send(appendEv(tone(2400)))
	if ev := cl.next(); ev["type"] != "error" || ev["error"].(map[string]any)["code"] != "missing_model" {
		t.Fatalf("append before model: %v", ev)
	}
	cl.send(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"whole","language":"zh"}}}}}`)
	ev := cl.next()
	if ev["type"] != "session.updated" || inputOf(ev["session"].(map[string]any))["turn_detection"] != nil {
		t.Fatalf("session.updated: %v", ev)
	}
	cl.send(`{"type":"input_audio_buffer.commit","event_id":"e"}`)
	if ev := cl.next(); ev["type"] != "error" || ev["error"].(map[string]any)["code"] != "input_audio_buffer_commit_empty" {
		t.Fatalf("empty commit: %v", ev)
	}
	cl.send(appendEv(tone(4800)))
	cl.send(`{"type":"input_audio_buffer.clear"}`)
	if ev := cl.next(); ev["type"] != "input_audio_buffer.cleared" {
		t.Fatalf("clear: %v", ev)
	}
	cl.send(appendEv(tone(rtRate / 2))) // 0.5 秒 → 16 kHz 下约 16000 字节
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	evs := cl.until("conversation.item.input_audio_transcription.completed")
	done := evs[len(evs)-1]
	if got := types(evs); got[0] != "input_audio_buffer.committed" || got[1] != "conversation.item.added" ||
		got[3] != "conversation.item.input_audio_transcription.delta" || done["item_id"] != evs[0]["item_id"] {
		t.Fatalf("events: %v", got)
	}
	tr := done["transcript"].(string)
	var n int
	if _, err := fmt.Sscanf(tr, "%d bytes", &n); err != nil || n < 15000 || n > 16100 || !strings.Contains(tr, `"source_language":"zh"`) || !strings.Contains(tr, `"x":1`) {
		t.Fatalf("transcript %q", tr)
	}
	u := done["usage"].(map[string]any)
	if u["type"] != "tokens" || u["total_tokens"] != 10.0 || u["input_token_details"].(map[string]any)["audio_tokens"] != 5.0 {
		t.Fatalf("usage: %v", u)
	}
	// 开始识别后不能换模型。
	cl.send(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"asr"}}}}}`)
	if ev := cl.next(); ev["type"] != "error" || ev["error"].(map[string]any)["param"] != "session.audio.input.transcription.model" {
		t.Fatalf("model change: %v", ev)
	}
}

// TestTranscriptionFailed：driver 用 turn_end 报错，变成这一条目的 .failed，连接还在。
func TestTranscriptionFailed(t *testing.T) {
	cl, _ := txDial(t, txServer(t)+`&model=whole&params={"fail":true}`)
	cl.send(appendEv(tone(4800)))
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	evs := cl.until("conversation.item.input_audio_transcription.failed")
	e := evs[len(evs)-1]["error"].(map[string]any)
	if e["code"] != "bad_audio" || !strings.Contains(e["message"].(string), "cannot hear") || evs[len(evs)-1]["item_id"] != evs[0]["item_id"] {
		t.Fatalf("failed: %v", evs[len(evs)-1])
	}
	cl.send(appendEv(tone(4800)))
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	if ev := cl.next(); ev["type"] != "input_audio_buffer.committed" {
		t.Fatalf("after failure: %v", ev)
	}
}

// TestModelsListTranscribe：/v1/models 列出声明了识别能力的 profile（哪怕只能 Duplex），带上能力和调用方式；
// 别的只能 Duplex 的（实时翻译）照旧不列。dashscope / gemini 只 Open 不联网。
func TestModelsListTranscribe(t *testing.T) {
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo-asr":  {Driver: "echo", Config: json.RawMessage(`{"asr":true}`)},
		"ds-asr":    {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-audio-3.1-asr-flash","api_key":"k"}`)},
		"gem-live":  {Driver: "gemini", Config: json.RawMessage(`{"model":"gemini-transcribe-live-1","api_key":"k"}`)},
		"translate": {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","api_key":"k"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gateway.Guard(New(gateway.HeaderResolver(eng, "local"), nil), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+rtTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v struct {
		Data []struct {
			ID         string               `json:"id"`
			Upstream   string               `json:"upstream"`
			Pricing    any                  `json:"pricing"`
			Transcribe *contract.Transcribe `json:"transcribe"`
			Modes      []string             `json:"modes"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range v.Data {
		if m.ID == "translate" { // 翻译模型照样列（OpenAI 格式列全部），但不带识别能力
			if m.Transcribe != nil {
				t.Errorf("translate: should not declare transcribe: %+v", m.Transcribe)
			}
			continue
		}
		if m.Transcribe == nil {
			t.Errorf("%s: no transcribe ability", m.ID)
			continue
		}
		got[m.ID] = strings.Join(m.Modes, ",")
		if m.ID == "ds-asr" && (!m.Transcribe.Diarize || m.Pricing == nil || m.Upstream != "alibaba-cn/qwen-audio-3.1-asr-flash") {
			t.Errorf("ds-asr: %+v %+v", m, m.Transcribe)
		}
		if m.ID == "gem-live" && (m.Transcribe.Vocabulary != 1000 || m.Pricing == nil) {
			t.Errorf("gem-live: %+v %+v", m, m.Transcribe)
		}
	}
	want := map[string]string{"echo-asr": "unary,duplex", "ds-asr": "unary", "gem-live": "duplex"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("listed %v, want %v", got, want)
	}
}

// TestTranscriptionRejects：不支持的参数、事件和模式一律回 error，不悄悄忽略。
func TestTranscriptionRejects(t *testing.T) {
	url := txServer(t)
	cl, _ := txDial(t, url+"&model=asr")
	for ev, param := range map[string]string{
		`{"type":"session.update","session":{"type":"realtime"}}`:                                                                                 "session.type",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"prompt":"hi"}}}}}`:                        "session.audio.input.transcription",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"delay":"low"}}}}}`:                        "session.audio.input.transcription",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":null}}}}`:                                   "session.audio.input.transcription",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"whole"}}}}}`:                      "session.audio.input.transcription.model",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"noise_reduction":{"type":"near_field"}}}}}`:                "session.audio.input",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"turn_detection":{"type":"server_vad","threshold":0.3}}}}}`: "session.audio.input.turn_detection",
		`{"type":"session.update","session":{"type":"transcription","include":["item.input_audio_transcription.logprobs"]}}`:                      "session",
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcmu"}}}}}`:                         "session.audio.input.format",
	} {
		cl.send(ev)
		got := cl.next()
		if got["type"] != "error" || got["error"].(map[string]any)["param"] != param {
			t.Errorf("%s: want error on %s, got %v", ev, param, got)
		}
	}
	for _, ev := range []string{`{"type":"response.create"}`, `{"type":"conversation.item.create","item":{}}`} {
		cl.send(ev)
		if got := cl.next(); got["type"] != "error" || got["error"].(map[string]any)["code"] != "unsupported_event" {
			t.Errorf("%s: %v", ev, got)
		}
	}

	// 只能 Unary 的 profile 不能开 VAD；只能 Duplex 的不能手动。
	cl2, _ := txDial(t, url+"&model=whole")
	cl2.send(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"turn_detection":{"type":"server_vad"}}}}}`)
	if got := cl2.next(); got["type"] != "error" || got["error"].(map[string]any)["param"] != "session.audio.input.turn_detection" {
		t.Errorf("vad on unary: %v", got)
	}
	cl3, _ := txDial(t, url+"&model=capt")
	cl3.send(`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"turn_detection":null}}}}`)
	if got := cl3.next(); got["type"] != "error" || got["error"].(map[string]any)["param"] != "session.audio.input.turn_detection" {
		t.Errorf("manual on duplex-only: %v", got)
	}

	// 握手：不收音频的 profile、不存在的 profile。
	for q, want := range map[string]int{"&model=text": 400, "&model=nope": 404} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, resp, err := websocket.Dial(ctx, url+q, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}}})
		cancel()
		if err == nil || resp == nil || resp.StatusCode != want {
			t.Errorf("%s: want %d, got %v %v", q, want, resp, errors.Unwrap(err))
		}
	}
}
