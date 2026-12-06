package dashscope

// 错误分类和结束原因的测试。样例全部抄自官方发布的东西（不是调上游录下来的），出处写在每条旁边：
//
//	SDK = dashscope-sdk-python v2.1.5（commit 6ecd574）
//
// 唯一一次真调用是阿里云欠费账号回的 Arrearage，见 ROADMAP「已知问题」与提交说明，不在单测里。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
)

// SDK dashscope/errors.py 的 _WIRE_TO_PUBLIC：每个服务端错误码都要落到和 SDK 一样的类别。
func TestClassifyWireCodes(t *testing.T) {
	for code, want := range map[string]contract.ErrorClass{
		"InvalidApiKey":              contract.UpstreamAuth,
		"AccessDenied":               contract.UpstreamPermission,
		"AccessDenied.Unpurchased":   contract.UpstreamPermission,
		"InvalidParameter":           contract.UpstreamBadRequest,
		"Model.NotExist":             contract.UpstreamNotFound,
		"DataInspectionFailed":       contract.UpstreamContentFilter,
		"Throttling":                 contract.UpstreamRateLimit,
		"Throttling.RateQuota":       contract.UpstreamRateLimit,
		"Throttling.AllocationQuota": contract.UpstreamRateLimit,
		"InternalError":              contract.UpstreamFailure,
		"ServiceUnavailable":         contract.UpstreamFailure,
		"GatewayTimeout":             contract.UpstreamFailure,
		"Arrearage":                  contract.UpstreamPermission, // SDK：欠费是被拒，不是可重试的额度用尽
		// 兼容接口的小写拼法（SDK tests/test_errors.py、tests/test_sse.py 的样例）
		"invalid_api_key":        contract.UpstreamAuth,
		"data_inspection_failed": contract.UpstreamContentFilter,
	} {
		// 状态码故意给 500：错误码优先于状态码（SDK error_from_status 先查 _CODE_MAP）。
		if got := classify(500, code, "m").Class; got != want {
			t.Errorf("%s → %v, want %v", code, got, want)
		}
	}
}

// SDK tests/test_errors.py test_status_only_mapping：没有错误码时按 HTTP 状态码。
func TestClassifyStatusFallback(t *testing.T) {
	for status, want := range map[int]contract.ErrorClass{
		400: contract.UpstreamBadRequest,
		401: contract.UpstreamAuth,
		403: contract.UpstreamPermission,
		404: contract.UpstreamNotFound,
		413: contract.UpstreamBadRequest,
		429: contract.UpstreamRateLimit,
		500: contract.UpstreamFailure,
		503: contract.UpstreamFailure,
		504: contract.UpstreamFailure,
		0:   contract.UpstreamFailure, // WebSocket 事件里没有状态码、错误码也认不出
	} {
		if got := classify(status, "", "").Class; got != want {
			t.Errorf("HTTP %d → %v, want %v", status, got, want)
		}
	}
}

// 错误体的几种形状，样例取自 SDK tests/test_errors.py。
func TestHTTPErrorBodies(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		class      contract.ErrorClass
		code, msg  string
	}{
		{"native", `{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"req-1"}`, 401,
			contract.UpstreamAuth, "InvalidApiKey", "Invalid API-key provided."},
		{"openai envelope", `{"error":{"message":"Incorrect API key provided.","type":"invalid_request_error","code":"invalid_api_key"}}`, 401,
			contract.UpstreamAuth, "invalid_api_key", "Incorrect API key provided."},
		{"anthropic envelope", `{"type":"error","error":{"type":"rate_limit_error","message":"Number of requests exceeded."}}`, 429,
			contract.UpstreamRateLimit, "rate_limit_error", "Number of requests exceeded."},
		{"native wins", `{"code":"InvalidParameter","message":"native says no","error":{"message":"nested","code":"nested_code"}}`, 400,
			contract.UpstreamBadRequest, "InvalidParameter", "native says no"},
		{"non-object error", `{"message":"plain","error":"oops"}`, 400, contract.UpstreamBadRequest, "", "plain"},
		{"content filter", `{"code":"DataInspectionFailed","message":"blocked"}`, 400, contract.UpstreamContentFilter, "DataInspectionFailed", "blocked"},
		// test_sse_error_body_wire_code_picks_the_class：错误体写成了 SSE
		{"sse body", "event:error\ndata:{\"code\":\"DataInspectionFailed\",\"message\":\"blocked\",\"request_id\":\"sse-req-2\"}", 400,
			contract.UpstreamContentFilter, "DataInspectionFailed", "blocked"},
		{"bare 500", `{"message":"boom"}`, 500, contract.UpstreamFailure, "", "boom"},
	}
	for _, c := range cases {
		var ue *contract.UpstreamError
		if !errors.As(httpError(c.status, []byte(c.body)), &ue) {
			t.Fatalf("%s: not an UpstreamError", c.name)
		}
		if ue.Class != c.class || ue.Code != c.code || ue.Message != c.msg || ue.Status != c.status {
			t.Errorf("%s: got %+v", c.name, ue)
		}
	}
}

type frameSink struct{ frames []contract.Frame }

func (s *frameSink) Put(_ context.Context, f contract.Frame) error {
	s.frames = append(s.frames, f)
	return nil
}

func (s *frameSink) text() string {
	var b strings.Builder
	for _, f := range s.frames {
		if f.Kind == contract.KindText {
			b.Write(f.Data)
		}
	}
	return b.String()
}

func (s *frameSink) turnEnd(t *testing.T) contract.TurnEnd {
	t.Helper()
	if len(s.frames) == 0 {
		t.Fatal("no frames")
	}
	te, ok := contract.ParseTurnEnd(s.frames[len(s.frames)-1])
	if !ok {
		t.Fatalf("last frame is not turn_end: %+v", s.frames[len(s.frames)-1])
	}
	return te
}

func call(sink contract.Sink) contract.Call {
	return contract.Call{Out: sink, Report: func(contract.Usage) {}}
}

// finish_reason → 结束原因。stop / tool_calls 见 SDK tests/test_chat.py，length 见 protocols/anthropic.py
// 的 _STOP_REASON_MAP（max_tokens → length）。
func TestChatFinishReason(t *testing.T) {
	for raw, want := range map[string]string{
		"stop": contract.TurnStop, "length": contract.TurnLength, "content_filter": contract.TurnContentFilter,
		"tool_calls": contract.TurnStop, // 我们不发工具，出现了也只能当正常结束，原值留在 Code
	} {
		s := &frameSink{}
		body := `{"choices":[{"message":{"content":"ok"},"finish_reason":"` + raw + `"}]}`
		if err := readUnary(context.Background(), strings.NewReader(body), call(s)); err != nil {
			t.Fatal(err)
		}
		if te := s.turnEnd(t); te.Reason != want || te.Code != raw || s.text() != "ok" {
			t.Errorf("unary %s: %+v text %q", raw, te, s.text())
		}
	}
	// 流式：finish_reason 在最后一个带内容的块，usage 块在其后，turn_end 等到 [DONE]。
	s := &frameSink{}
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"length\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	if err := readSSE(context.Background(), strings.NewReader(stream), call(s)); err != nil {
		t.Fatal(err)
	}
	if te := s.turnEnd(t); te.Reason != contract.TurnLength || s.text() != "Hello" {
		t.Fatalf("stream: %+v %q", te, s.text())
	}
}

// 流里的错误块，样例取自 SDK tests/test_sse.py。
func TestChatStreamErrors(t *testing.T) {
	// test_openai_stream_raises_on_error_event：吐了 "Hel" 之后被内容审核拦下 → 这一轮以 content_filter 结束。
	s := &frameSink{}
	stream := "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"content filtered\",\"type\":\"invalid_request_error\",\"code\":\"data_inspection_failed\"}}\n\n"
	if err := readSSE(context.Background(), strings.NewReader(stream), call(s)); err != nil {
		t.Fatal(err)
	}
	if te := s.turnEnd(t); te.Reason != contract.TurnContentFilter || te.Code != "data_inspection_failed" || s.text() != "Hel" {
		t.Fatalf("filtered mid-stream: %+v %q", te, s.text())
	}
	// 原生拼法、一个字都还没出就被拦：整个请求按上游错误返回（网关回 400）。
	s = &frameSink{}
	err := readSSE(context.Background(), strings.NewReader("data: {\"code\":\"DataInspectionFailed\",\"message\":\"blocked\"}\n\n"), call(s))
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamContentFilter || len(s.frames) != 0 {
		t.Fatalf("filtered before output: %v %+v", err, s.frames)
	}
	// 其他错误（限流）即使已经出过字也照常报错。
	s = &frameSink{}
	stream = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: {\"error\":{\"code\":\"Throttling\",\"message\":\"slow down\"}}\n\n"
	err = readSSE(context.Background(), strings.NewReader(stream), call(s))
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamRateLimit || ue.Code != "Throttling" {
		t.Fatalf("throttled mid-stream: %v", err)
	}
	// HTTP 200 的整包响应里装着错误（SDK tests/test_errors.py test_business_error_on_http_200）。
	err = readUnary(context.Background(), strings.NewReader(`{"code":"DataInspectionFailed","message":"output blocked","request_id":"r2"}`), call(&frameSink{}))
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamContentFilter {
		t.Fatalf("business error on 200: %v", err)
	}
}

// response.done → 结束原因，样例取自 SDK tests/test_audio_omni_session.py 与 tests/test_audio_samples.py。
// incomplete 那两条是 OpenAI Realtime 的同名字段，SDK 里没有样例。
func TestLiveResponseDone(t *testing.T) {
	cases := []struct{ raw, reason, code, msg string }{
		{`{"type":"response.done","response":{"status":"completed"}}`, contract.TurnStop, "completed", ""},
		{`{"type":"response.done","response":{"id":"r1"}}`, contract.TurnStop, "", ""},
		{`{"type":"response.done","response":{"id":"r1","status":"cancelled","status_details":{"type":"cancelled","reason":"client_cancelled"}}}`,
			contract.TurnInterrupted, "client_cancelled", ""},
		{`{"type":"response.done","response":{"id":"r1","status":"failed","status_details":{"type":"failed","error":{"code":"InternalError","message":"generation failed"}}}}`,
			contract.TurnError, "InternalError", "generation failed"},
		{`{"type":"response.done","response":{"status":"incomplete","status_details":{"type":"incomplete","reason":"max_output_tokens"}}}`,
			contract.TurnLength, "max_output_tokens", ""},
		{`{"type":"response.done","response":{"status":"incomplete","status_details":{"type":"incomplete","reason":"content_filter"}}}`,
			contract.TurnContentFilter, "content_filter", ""},
	}
	for _, c := range cases {
		s := &frameSink{}
		r := &liveReceiver{call: call(s), refs: map[string]string{}, text: map[string]string{}}
		if err := r.handle(context.Background(), liveEv(t, c.raw)); err != nil {
			t.Fatal(err)
		}
		if te := s.turnEnd(t); te.Reason != c.reason || te.Code != c.code || te.Message != c.msg {
			t.Errorf("%s → %+v", c.raw, te)
		}
	}
}

// 实时接口的错误事件：标准 error 事件（SDK tests/test_audio_ws_session.py）和网关层的顶层 code。
func TestLiveErrorEvents(t *testing.T) {
	for raw, want := range map[string]contract.ErrorClass{
		`{"type":"error","error":{"type":"invalid_request_error","code":"InvalidParameter","message":"correct the input"}}`: contract.UpstreamBadRequest,
		`{"type":"error","error":{"code":"Throttling","message":"slow down"}}`:                                              contract.UpstreamRateLimit,
		`{"code":"Arrearage","message":"Access denied, please make sure your account is in good standing."}`:                contract.UpstreamPermission,
	} {
		err := liveEv(t, raw).err()
		var ue *contract.UpstreamError
		if !errors.As(err, &ue) || ue.Class != want {
			t.Errorf("%s → %v", raw, err)
		}
	}
}
