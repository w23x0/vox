package compatgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

func trServer(t *testing.T) string {
	t.Helper()
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo16k": {Driver: "echo", Config: json.RawMessage(`{"audio":{"codec":"pcm16","rate":16000,"channels":1}}`)},
		"capt":    {Driver: "rt-test-captions"},
		"text":    {Driver: "test-text-only"},
	}}); err != nil {
		t.Fatal(err)
	}
	s := &server{resolve: gateway.HeaderResolver(eng, "local"), rtIdle: time.Second, rtFirstWait: time.Second}
	h := gateway.Guard(s.mux(), gateway.GuardConfig{Token: rtTok, Deny: Deny})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime/translations?"
}

// textOnly 声明不收音频：翻译接口在握手时就该拒绝。
type textOnly struct{}

func (textOnly) Open(json.RawMessage) (contract.Model, error) { return textOnly{}, nil }
func (textOnly) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}}
}
func (textOnly) Run(context.Context, contract.Call) error { return nil }

func init() { contract.Register("test-text-only", textOnly{}) }

func trDial(t *testing.T, url string, opts *websocket.DialOptions) *rtClient {
	t.Helper()
	if opts == nil {
		opts = &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(rtReadLimit)
	t.Cleanup(func() { c.CloseNow() })
	cl := &rtClient{t, c}
	ev := cl.next()
	if s, _ := ev["session"].(map[string]any); ev["type"] != "session.created" || s["type"] != "translation" {
		t.Fatalf("first event: %v", ev)
	}
	return cl
}

// TestTranslationsEcho：音频 24k → 16k（模型）→ 24k 往返；session.close 之后回 session.closed 并正常关闭。
func TestTranslationsEcho(t *testing.T) {
	cl := trDial(t, trServer(t)+"model=echo16k", nil)
	cl.send(`{"type":"session.update","session":{"type":"translation","audio":{"output":{"language":"en"},"input":{"transcription":{"model":"any"}}}}}`)
	ev := cl.next()
	s := ev["session"].(map[string]any)["audio"].(map[string]any)
	if ev["type"] != "session.updated" || s["output"].(map[string]any)["language"] != "en" ||
		s["input"].(map[string]any)["transcription"].(map[string]any)["model"] != "any" {
		t.Fatalf("session.updated: %v", ev)
	}
	in := tone(rtRate)
	for off := 0; off < len(in); off += 9600 { // 200 ms 一段，和 OpenAI 建议的一样
		cl.send(`{"type":"session.input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(in[off:off+9600]) + `"}`)
	}
	// 会话开了以后不能再改目标语种；转写开关随时能改。
	cl.send(`{"type":"session.update","event_id":"u2","session":{"audio":{"output":{"language":"fr"}}}}`)
	cl.send(`{"type":"session.close"}`)
	var out []byte
	var sawLangErr bool
	evs := cl.until("session.closed")
	for _, ev := range evs {
		switch ev["type"] {
		case "session.output_audio.delta":
			if ev["sample_rate"] != float64(rtRate) || ev["format"] != "pcm16" || ev["channels"] != 1.0 {
				t.Fatalf("audio delta fields: %v", ev)
			}
			b, _ := base64.StdEncoding.DecodeString(ev["delta"].(string))
			out = append(out, b...)
		case "error":
			e := ev["error"].(map[string]any)
			sawLangErr = e["event_id"] == "u2" && e["param"] == "session.audio.output.language"
		}
	}
	if !sawLangErr {
		t.Errorf("changing the language after start should fail: %v", types(evs))
	}
	if d := len(in) - len(out); d < 0 || d > rtRate/50*2 {
		t.Fatalf("got %d bytes back, sent %d", len(out), len(in))
	}
	if c := bestCorr(samples(in), samples(out)); c < 0.99 {
		t.Fatalf("correlation %.4f", c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := cl.c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("after session.closed: %v", err)
	}
}

// TestTranslationsCaptions：原文 / 译文字幕快照变成只追加的增量；没开 transcription 不推原文；
// 改写了已出的字的那一句不再发增量。
func TestTranslationsCaptions(t *testing.T) {
	cl := trDial(t, trServer(t)+"model=capt", nil)
	pcm := base64.StdEncoding.EncodeToString(make([]byte, 960))
	cl.send(`{"type":"session.input_audio_buffer.append","audio":"` + pcm + `"}`)
	// 等第一轮的两个译文增量：文本 / 控制走同一条有序订阅，看到它们时第一轮的原文字幕已经处理过了
	// （音频走另一条订阅，不能拿它判断）。
	first := cl.until("session.output_transcript.delta")
	first = append(first, cl.until("session.output_transcript.delta")...)
	cl.send(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"m"}}}}}`)
	cl.until("session.updated")
	cl.send(`{"type":"session.input_audio_buffer.append","audio":"` + pcm + `"}`)
	cl.send(`{"type":"session.close"}`)
	evs := append(first, cl.until("session.closed")...)
	// 第一段音频时还没开转写：原文只来自第二段。译文 "Hello" → "Hello wor" → 改写成 "Hello, world"：增量停在 "Hello wor"。
	if got := joined(evs, "session.input_transcript.delta", "delta"); got != "你好世界" {
		t.Errorf("input transcript: %q", got)
	}
	if got := joined(evs, "session.output_transcript.delta", "delta"); got != "Hello worHello wor" {
		t.Errorf("output transcript: %q (%v)", got, types(evs))
	}
}

// TestTranslationsRejects：不支持的事件 / 参数回 error 事件；不收音频的模型握手时 400；子协议鉴权。
func TestTranslationsRejects(t *testing.T) {
	base := trServer(t)
	cl := trDial(t, base+"model=echo16k", nil)
	for _, c := range []struct{ ev, code, param string }{
		{`{"type":"response.create"}`, "unsupported_event", ""},
		{`{"type":"input_audio_buffer.append","audio":""}`, "unsupported_event", ""},
		{`{"type":"session.update","session":{"audio":{"input":{"noise_reduction":{"type":"near_field"}}}}}`, "unsupported_parameter", "session.audio.input"},
		{`{"type":"session.update","session":{"type":"realtime"}}`, "unsupported_parameter", "session.type"},
		{`{"type":"session.update","session":{"model":"other"}}`, "unsupported_parameter", "session.model"},
		{`{"type":"session.update","session":{"instructions":"x"}}`, "unsupported_parameter", "session"},
		{`{"type":"session.input_audio_buffer.append","audio":"!!"}`, "invalid_value", "audio"},
	} {
		cl.send(c.ev)
		ev := cl.next()
		e, _ := ev["error"].(map[string]any)
		if ev["type"] != "error" || e["code"] != c.code || (c.param != "" && e["param"] != c.param) {
			t.Errorf("%s → %v", c.ev, ev)
		}
	}
	// 没开过会话就 close：直接 session.closed。
	cl.send(`{"type":"session.close"}`)
	if ev := cl.next(); ev["type"] != "session.closed" {
		t.Fatalf("close without session: %v", ev)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, base+"model=text", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + rtTok}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("text-only model: %v %v", err, resp)
	}
	// 浏览器写法：令牌放在子协议里，服务端只回选 realtime。
	c2 := trDial(t, base+"model=echo16k", &websocket.DialOptions{Subprotocols: []string{"realtime", gateway.RealtimeKeyProtocol + rtTok}})
	if p := c2.c.Subprotocol(); p != "realtime" {
		t.Fatalf("subprotocol %q", p)
	}
	_, resp, err = websocket.Dial(ctx, base+"model=echo16k", &websocket.DialOptions{Subprotocols: []string{"realtime", gateway.RealtimeKeyProtocol + "wrong"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %v %v", err, resp)
	}
}
