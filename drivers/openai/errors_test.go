package openai

// 错误分类和结束原因的测试。没有密钥，样例来自官方发布的东西，出处写在每条旁边（2026-12-06 取）：
//
//	[EC] https://developers.openai.com/api/docs/guides/error-codes.md（错误码、type 与 HTTP 状态的对应）
//	[PY] openai-python 3.65.0（_client.py _make_status_error、_exceptions.py APIError、_streaming.py）
//	[CC] https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create.md
//
// [EC] 只给了码、type 和状态码，没给完整 JSON；下面「构造」的错误体，字段形状按 [PY] APIError
// （{"error":{"message","type","param","code"}}），取值按 [EC] 表格。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

func TestClassifyCodes(t *testing.T) {
	cases := []struct {
		status    int
		typ, code string
		want      contract.ErrorClass
	}{
		// [EC] 表格的各行（invalid_api_key / model_not_found 码名非 [EC] 原文，见 errors.go codeClass 注释）
		{401, "invalid_request_error", "invalid_api_key", contract.UpstreamAuth},
		{429, "insufficient_quota", "credit_balance_exhausted", contract.UpstreamPermission},
		{429, "insufficient_quota", "organization_spend_limit_exceeded", contract.UpstreamPermission},
		{429, "insufficient_quota", "project_spend_limit_exceeded", contract.UpstreamPermission},
		{429, "insufficient_quota", "api_key_spend_limit_exceeded", contract.UpstreamPermission},
		{429, "insufficient_quota", "organization_usage_limit_exceeded", contract.UpstreamPermission},
		{429, "insufficient_quota", "", contract.UpstreamPermission}, // [EC]：type 可能仍是 insufficient_quota
		{429, "rate_limit_error", "slow_down", contract.UpstreamRateLimit},
		{0, "", "rate_limit_exceeded", contract.UpstreamRateLimit}, // 码名非 [EC] 原文，见 errors.go codeClass 注释
		{503, "service_unavailable_error", "server_is_overloaded", contract.UpstreamFailure},
		{404, "invalid_request_error", "model_not_found", contract.UpstreamNotFound},
		// 没有认得的码 / type：按 [PY] _make_status_error 的状态码
		{400, "invalid_request_error", "", contract.UpstreamBadRequest},
		{401, "", "", contract.UpstreamAuth},
		{403, "", "unsupported_country_region_territory", contract.UpstreamPermission},
		{404, "", "", contract.UpstreamNotFound},
		{409, "", "", contract.UpstreamBadRequest},
		{422, "", "", contract.UpstreamBadRequest},
		{429, "", "", contract.UpstreamRateLimit},
		{500, "", "", contract.UpstreamFailure},
		// WebSocket error 事件（没有状态码）：[RT] 样例的 invalid_request_error / server_error
		{0, "invalid_request_error", "invalid_event", contract.UpstreamBadRequest},
		{0, "server_error", "", contract.UpstreamFailure},
		{0, "", "", contract.UpstreamFailure},
	}
	for _, c := range cases {
		e := classify(c.status, c.typ, c.code, "m")
		if e.Class != c.want {
			t.Errorf("%d %s/%s → %v, want %v", c.status, c.typ, c.code, e.Class, c.want)
		}
		if c.code == "" && e.Code != c.typ {
			t.Errorf("%d %s: Code = %q, want type as fallback", c.status, c.typ, e.Code)
		}
	}
}

func TestErrorBodyShapes(t *testing.T) {
	for _, c := range []struct{ name, body, typ, code, msg string }{
		// 构造：[EC]「429 - Slow down」（type rate_limit_error、code slow_down）
		{"envelope", `{"error":{"message":"Please slow down","type":"rate_limit_error","param":null,"code":"slow_down"}}`, "rate_limit_error", "slow_down", "Please slow down"},
		// [PY] body.get("error", body)：没有 error 外壳时错误对象本身
		{"bare", `{"message":"bad","type":"invalid_request_error","code":null}`, "invalid_request_error", "", "bad"},
		// [PY] APIError：code 不是字符串时 str(code)
		{"numeric code", `{"error":{"message":"x","type":"server_error","code":500}}`, "server_error", "500", "x"},
	} {
		a, ok := errorBody([]byte(c.body))
		if !ok || a.Type != c.typ || a.code() != c.code || a.Message != c.msg {
			t.Errorf("%s: %+v ok=%v", c.name, a, ok)
		}
	}
	if a, ok := errorBody([]byte("upstream connect error")); ok || a.Message != "upstream connect error" {
		t.Errorf("non-JSON body: %+v ok=%v", a, ok)
	}
}

func TestResponseTurnEndUnknown(t *testing.T) {
	// 文档以外的取值：按正常结束，原值留在 Code。
	if te := responseTurnEnd("incomplete", &statusDetails{Reason: "something_new"}); te.Reason != contract.TurnStop || te.Code != "incomplete:something_new" {
		t.Errorf("%+v", te)
	}
	if te := responseTurnEnd("failed", nil); te.Reason != contract.TurnError || te.Code != "failed" {
		t.Errorf("%+v", te)
	}
}

// chatServer 回固定状态码和响应体。
func chatServer(t *testing.T, status int, body string) contract.Model {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"gpt-4.1-mini","endpoint":%q,"api_key":"k"}`, srv.URL+"/v1")))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func runChat(m contract.Model, mode contract.Mode) (*wsfake.Sink, error) {
	in := make(chan contract.Frame, 1)
	in <- contract.Text("hi")
	close(in)
	out := wsfake.NewSink()
	return out, m.Run(context.Background(), contract.Call{Mode: mode, In: in, Out: out, Report: func(contract.Usage) {}})
}

func TestChatHTTPError(t *testing.T) {
	// 构造：[EC]「429 - Credit balance exhausted」。重试没用，归 403 类，厂商错误码原样带出。
	m := chatServer(t, 429, `{"error":{"message":"You have no prepaid credits remaining.","type":"insufficient_quota","param":null,"code":"credit_balance_exhausted"}}`)
	_, err := runChat(m, contract.Unary)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission || ue.Status != 429 || ue.Code != "credit_balance_exhausted" {
		t.Fatalf("err = %v", err)
	}
}

func TestChatFinishReasons(t *testing.T) {
	// [CC] 的非流式 Response example，把 finish_reason 换成 length / content_filter（取值见 [PY] chat_completion.py）。
	for _, fr := range []struct {
		raw  string
		want contract.TurnEnd
	}{
		{"length", contract.TurnEnd{Reason: contract.TurnLength, Code: "length"}},
		{"content_filter", contract.TurnEnd{Reason: contract.TurnContentFilter, Code: "content_filter"}},
		{"tool_calls", contract.TurnEnd{Reason: contract.TurnStop, Code: "tool_calls"}},
	} {
		body := `{"id":"chatcmpl-B9MBs8CjcvOU2jLn4n570S5qMJKcT","object":"chat.completion","created":1741569952,"model":"gpt-6.2-astra","choices":[{"index":0,"message":{"role":"assistant","content":"Hello! How can I assist you today?","refusal":null,"annotations":[]},"logprobs":null,"finish_reason":"` + fr.raw + `"}]}`
		out, err := runChat(chatServer(t, 200, body), contract.Unary)
		if err != nil {
			t.Fatal(err)
		}
		if got := out.TurnEnds(); len(got) != 1 || got[0] != fr.want {
			t.Errorf("%s: turn ends = %+v", fr.raw, got)
		}
	}
	// 流式：[CC] Streaming 样例的块，最后一块的 finish_reason 换成 length；turn_end 在 [DONE] 后、所有文本之后。
	stream := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-6.2-astra","choices":[{"index":0,"delta":{"content":"Hello"},"logprobs":null,"finish_reason":null}]}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-6.2-astra","choices":[{"index":0,"delta":{},"logprobs":null,"finish_reason":"length"}]}

data: [DONE]

`
	out, err := runChat(chatServer(t, 200, stream), contract.ServerStream)
	if err != nil {
		t.Fatal(err)
	}
	all := out.All()
	if len(all) != 2 || string(all[0].Data) != "Hello" {
		t.Fatalf("frames = %+v", all)
	}
	if te, ok := contract.ParseTurnEnd(all[1]); !ok || te.Reason != contract.TurnLength {
		t.Errorf("last frame = %+v", all[1])
	}
}

func TestChatStreamError(t *testing.T) {
	// [PY] _streaming.py：流里 data 带 error 就抛 APIError。错误块是构造的（[EC]「503 - Model temporarily overloaded」）。
	stream := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}

data: {"error":{"message":"The model is overloaded.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded"}}

`
	out, err := runChat(chatServer(t, 200, stream), contract.ServerStream)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamFailure || ue.Code != "server_is_overloaded" {
		t.Fatalf("err = %v", err)
	}
	if len(out.TurnEnds()) != 0 {
		t.Error("no turn_end on error")
	}
}

func TestDialError(t *testing.T) {
	// WebSocket 握手被拒：按状态码和错误体归类。错误体是构造的（[EC]「401 - Incorrect API key provided」）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"Incorrect API key provided: sk-xx***xx.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`)
	}))
	defer srv.Close()
	for _, model := range []string{"gpt-realtime-2", "gpt-realtime-translate"} {
		s := start(t, fmt.Sprintf(`{"model":%q,"endpoint":%q,"api_key":"k"}`, model, srv.URL+"/v1"), `{}`)
		err := s.wait(t)
		var ue *contract.UpstreamError
		if !errors.As(err, &ue) || ue.Class != contract.UpstreamAuth || ue.Status != 401 || ue.Code != "invalid_api_key" {
			t.Errorf("%s: err = %v", model, err)
		}
		if strings.Contains(err.Error(), "Bearer") {
			t.Errorf("%s: error leaks auth header: %v", model, err)
		}
	}
}
