package compatgw

// 结束原因和上游错误在各兼容格式里的映射。这里的测试 driver 只是按参数吐指定的 turn_end / 错误，
// 用来覆盖网关的映射表，不模拟任何厂商；dashscope 自己怎么从上游事件得出这些原因见 drivers/dashscope 的测试。

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
)

// turnDriver：
//
//	Unary / ServerStream  吐 "ab"，再按 Params 发 turn_end（{"reason":…}）或返回上游错误
//	                      （{"fail":{"class":n,"code":…,"status":n},"after_output":bool}）
//	Duplex                每个纯文本帧当作「这一轮该怎么结束」：先吐三段音频和一段文本，再发 turn_end{reason: 文本}
type turnDriver struct{}

func (turnDriver) Open(json.RawMessage) (contract.Model, error) { return turnDriver{}, nil }

type turnParams struct {
	Reason string `json:"reason"`
	Fail   *struct {
		Class  contract.ErrorClass `json:"class"`
		Code   string              `json:"code"`
		Status int                 `json:"status"`
	} `json:"fail"`
	AfterOutput bool `json:"after_output"`
}

func (turnDriver) Run(ctx context.Context, c contract.Call) error {
	var p turnParams
	_ = json.Unmarshal(c.Params, &p)
	if c.Mode != contract.Duplex {
		for range c.In {
		}
		if p.Fail != nil && !p.AfterOutput {
			return &contract.UpstreamError{Class: p.Fail.Class, Code: p.Fail.Code, Status: p.Fail.Status, Message: "test"}
		}
		if err := c.Out.Put(ctx, contract.Text("ab")); err != nil {
			return err
		}
		if p.Fail != nil {
			return &contract.UpstreamError{Class: p.Fail.Class, Code: p.Fail.Code, Status: p.Fail.Status, Message: "test"}
		}
		return c.Out.Put(ctx, contract.TurnEnd{Reason: p.Reason, Code: "raw-" + p.Reason}.Frame())
	}
	for f := range c.In {
		if f.Kind != contract.KindText || f.Codec != contract.CodecText {
			continue
		}
		for i := 0; i < 3; i++ {
			if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: make([]byte, 4800)}); err != nil {
				return err
			}
		}
		if err := c.Out.Put(ctx, contract.Text("out")); err != nil {
			return err
		}
		if err := c.Out.Put(ctx, contract.TurnEnd{Reason: string(f.Data), Code: "C1", Message: "boom"}.Frame()); err != nil {
			return err
		}
	}
	return nil
}

func init() { contract.Register("test-turns", turnDriver{}) }

func turnsServer(t *testing.T, idle time.Duration) *httptest.Server {
	t.Helper()
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo":  {Driver: "echo"},
		"turns": {Driver: "test-turns"},
	}}); err != nil {
		t.Fatal(err)
	}
	s := &server{resolve: gateway.HeaderResolver(eng, "local"), rtIdle: idle, rtFirstWait: idle}
	srv := httptest.NewServer(gateway.Guard(s.mux(), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, srv *httptest.Server, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+rtTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func jsonOf(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %q", s)
	}
	return v
}

// sseData 返回所有 data 行解出的 JSON（[DONE] 跳过）。
func sseData(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok && d != "[DONE]" {
			out = append(out, jsonOf(t, d))
		}
	}
	return out
}

// requests 构造三种格式的同一个请求。extra 是各自要额外塞进请求体的字段（以逗号结尾）；
// Anthropic 的 max_tokens 必填，extra 里没有时补 100。
func requests(model string, stream bool, chatExtra, respExtra, msgExtra string) (chat, responses, messages string) {
	st := "false"
	if stream {
		st = "true"
	}
	if !strings.Contains(msgExtra, "max_tokens") {
		msgExtra += `"max_tokens":100,`
	}
	chat = `{"model":"` + model + `","stream":` + st + `,` + chatExtra + `"messages":[{"role":"user","content":"hello"}]}`
	responses = `{"model":"` + model + `","stream":` + st + `,` + respExtra + `"input":"hello"}`
	messages = `{"model":"` + model + `","stream":` + st + `,` + msgExtra + `"messages":[{"role":"user","content":"hello"}]}`
	return
}

// TestFinishReasons：三种格式的结束原因，非流式和流式。echo + max_tokens 是真截断（echo 按字符截），
// content_filter 来自测试 driver（参数只有 Chat Completions 会透传，另两种格式直接测映射函数）。
func TestFinishReasons(t *testing.T) {
	srv := turnsServer(t, time.Second)
	type want struct{ chat, respStatus, respReason, stop string }
	run := func(name string, extra [3]string, w want) {
		t.Helper()
		for _, stream := range []bool{false, true} {
			chat, responses, messages := requests("echo", stream, extra[0], extra[1], extra[2])
			var finish, status, reason, stop any
			_, b := post(t, srv, "/v1/chat/completions", chat)
			if stream {
				evs := sseData(t, b)
				finish = evs[len(evs)-1]["choices"].([]any)[0].(map[string]any)["finish_reason"]
			} else {
				finish = jsonOf(t, b)["choices"].([]any)[0].(map[string]any)["finish_reason"]
			}
			_, b = post(t, srv, "/v1/responses", responses)
			r := jsonOf(t, "{}")
			if stream {
				evs := sseData(t, b)
				fin := evs[len(evs)-1]
				if fin["type"] != "response."+w.respStatus {
					t.Errorf("%s responses stream: last event %v", name, fin["type"])
				}
				r = fin["response"].(map[string]any)
			} else {
				r = jsonOf(t, b)
			}
			status = r["status"]
			if d, ok := r["incomplete_details"].(map[string]any); ok {
				reason = d["reason"]
			} else if r["incomplete_details"] != nil {
				reason = r["incomplete_details"]
			}
			_, b = post(t, srv, "/v1/messages", messages)
			if stream {
				for _, ev := range sseData(t, b) {
					if ev["type"] == "message_delta" {
						stop = ev["delta"].(map[string]any)["stop_reason"]
					}
				}
			} else {
				stop = jsonOf(t, b)["stop_reason"]
			}
			var wantReason any
			if w.respReason != "" {
				wantReason = w.respReason
			}
			if finish != w.chat || status != w.respStatus || reason != wantReason || stop != w.stop {
				t.Errorf("%s stream=%v: finish %v, status %v / %v, stop %v", name, stream, finish, status, reason, stop)
			}
		}
	}
	run("stop", [3]string{}, want{"stop", "completed", "", "end_turn"})
	// Responses 的 max_output_tokens、Anthropic 的 max_tokens 都换算成 driver 的 max_tokens。
	run("length", [3]string{`"max_tokens":2,`, `"max_output_tokens":2,`, `"max_tokens":2,`},
		want{"length", "incomplete", "max_output_tokens", "max_tokens"})

	_, b := post(t, srv, "/v1/chat/completions", `{"model":"turns","reason":"content_filter","messages":[{"role":"user","content":"x"}]}`)
	if ch := jsonOf(t, b)["choices"].([]any)[0].(map[string]any); ch["finish_reason"] != "content_filter" || ch["message"].(map[string]any)["content"] != "ab" {
		t.Errorf("content_filter chat: %v", ch)
	}
	if s, d := outcome(contract.TurnEnd{Reason: contract.TurnContentFilter}); s != "incomplete" || d["reason"] != "content_filter" {
		t.Errorf("responses content_filter: %v %v", s, d)
	}
	if stopReason(contract.TurnEnd{Reason: contract.TurnContentFilter}) != "refusal" {
		t.Error("messages content_filter")
	}
	// driver 报这一轮出错 → 整个请求失败（502，带 driver 给的码）。
	st, b := post(t, srv, "/v1/chat/completions", `{"model":"turns","reason":"error","messages":[{"role":"user","content":"x"}]}`)
	if e := jsonOf(t, b)["error"].(map[string]any); st != 502 || e["code"] != "raw-error" {
		t.Errorf("turn error: %d %v", st, e)
	}
}

// TestUpstreamErrors：上游错误按 driver 归的类回状态码，三种格式各按自己的错误体写，带上游错误码。
func TestUpstreamErrors(t *testing.T) {
	srv := turnsServer(t, time.Second)
	cases := []struct {
		class   contract.ErrorClass
		code    string
		status  int
		anthrop string
	}{
		{contract.UpstreamPermission, "Arrearage", 403, "permission_error"},
		{contract.UpstreamAuth, "InvalidApiKey", 401, "authentication_error"},
		{contract.UpstreamBadRequest, "InvalidParameter", 400, "invalid_request_error"},
		{contract.UpstreamContentFilter, "DataInspectionFailed", 400, "invalid_request_error"},
		{contract.UpstreamRateLimit, "Throttling", 429, "rate_limit_error"},
		{contract.UpstreamNotFound, "Model.NotExist", 404, "not_found_error"},
		{contract.UpstreamFailure, "InternalError", 502, "api_error"},
	}
	for _, c := range cases {
		fail := `"fail":{"class":` + string(rune('0'+c.class)) + `,"code":"` + c.code + `","status":400},`
		for _, stream := range []bool{false, true} {
			chat, _, _ := requests("turns", stream, fail, "", "")
			st, b := post(t, srv, "/v1/chat/completions", chat)
			e, _ := jsonOf(t, b)["error"].(map[string]any)
			if st != c.status || e["code"] != c.code || !strings.Contains(e["message"].(string), c.code) {
				t.Errorf("chat %s stream=%v: %d %s", c.code, stream, st, b)
			}
		}
		// Anthropic 格式的错误类型（错误码写在 message 里：Anthropic 的错误体没有 code 字段）。
		w := httptest.NewRecorder()
		failEngine(messagesDialect, w, &contract.UpstreamError{Class: c.class, Code: c.code, Status: 400, Message: "m"})
		v := jsonOf(t, w.Body.String())
		if w.Code != c.status || v["type"] != "error" || v["error"].(map[string]any)["type"] != c.anthrop ||
			!strings.Contains(v["error"].(map[string]any)["message"].(string), c.code) {
			t.Errorf("messages %s: %d %v", c.code, w.Code, v)
		}
		w = httptest.NewRecorder()
		failEngine(responsesDialect, w, &contract.UpstreamError{Class: c.class, Code: c.code, Message: "m"})
		if e := jsonOf(t, w.Body.String())["error"].(map[string]any); w.Code != c.status || e["code"] != c.code {
			t.Errorf("responses %s: %d %v", c.code, w.Code, e)
		}
	}
	// 已经吐过字之后出错：流里报错（Chat 是带 error 的 data，Responses 是 response.failed）。
	st, b := post(t, srv, "/v1/chat/completions", `{"model":"turns","stream":true,"after_output":true,"fail":{"class":6,"code":"Throttling"},"messages":[{"role":"user","content":"x"}]}`)
	evs := sseData(t, b)
	if st != 200 || evs[len(evs)-1]["error"].(map[string]any)["code"] != "Throttling" {
		t.Errorf("mid-stream error: %d %s", st, b)
	}
}

// TestRealtimeTurnEnd：driver 发 turn_end 时 response 立即结束（rtIdle 故意设成 10 秒），status 按原因；
// 这一轮的音频都在 response.done 之前。
func TestRealtimeTurnEnd(t *testing.T) {
	cl := rtDial(t, turnsServer(t, 10*time.Second), "model=turns")
	cl.send(`{"type":"session.update","session":{"audio":{"input":{"turn_detection":null}}}}`)
	cl.next()
	for _, c := range []struct{ reason, status, detail string }{
		{"stop", "completed", ""},
		{"length", "incomplete", "max_output_tokens"},
		{"content_filter", "incomplete", "content_filter"},
		{"interrupted", "cancelled", "turn_detected"},
		{"error", "failed", ""},
	} {
		cl.send(`{"type":"conversation.item.create","item":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + c.reason + `"}]}}`)
		cl.until("conversation.item.done")
		start := time.Now()
		cl.send(`{"type":"response.create"}`)
		evs := cl.until("response.done")
		if time.Since(start) > 3*time.Second {
			t.Fatalf("%s: response.done took %v (waited for idle?)", c.reason, time.Since(start))
		}
		var audio int
		for _, ev := range evs {
			if ev["type"] == "response.output_audio.delta" {
				b, _ := base64.StdEncoding.DecodeString(ev["delta"].(string))
				audio += len(b)
			}
		}
		if audio < 3*4800-480 { // 24k 进 24k 出，重采样器可能留几个样本的尾巴
			t.Errorf("%s: only %d audio bytes before response.done", c.reason, audio)
		}
		done := evs[len(evs)-1]["response"].(map[string]any)
		if done["status"] != c.status {
			t.Errorf("%s: status %v", c.reason, done["status"])
		}
		d, _ := done["status_details"].(map[string]any)
		switch {
		case c.detail != "" && d["reason"] != c.detail:
			t.Errorf("%s: details %v", c.reason, d)
		case c.reason == "error" && d["error"].(map[string]any)["code"] != "C1":
			t.Errorf("error details %v", d)
		}
	}
}
