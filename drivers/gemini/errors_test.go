package gemini

// 错误分类和结束原因的测试。没有密钥，样例来自官方发布的东西，出处写在每条旁边：
//
//	[E] google-genai 3.7.0 tests/errors/test_api_error.py
//	[R] google-genai 3.7.0 tests/live/test_live_response.py
//	[T] google-genai 3.7.0 tests/live/test_live.py
//
// 构造的样例单独注明（字段形状同 [E] 的错误体，取值按 errors.go 顶部列的文档）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

func TestClassifyStatus(t *testing.T) {
	for _, c := range []struct {
		http           int
		status, reason string
		want           contract.ErrorClass
	}{
		{400, "INVALID_ARGUMENT", "", contract.UpstreamBadRequest},
		{400, "INVALID_ARGUMENT", "API_KEY_INVALID", contract.UpstreamAuth},
		{400, "FAILED_PRECONDITION", "", contract.UpstreamPermission},
		{401, "UNAUTHENTICATED", "", contract.UpstreamAuth},
		{403, "PERMISSION_DENIED", "", contract.UpstreamPermission},
		{404, "NOT_FOUND", "", contract.UpstreamNotFound},
		{429, "RESOURCE_EXHAUSTED", "", contract.UpstreamRateLimit},
		{500, "INTERNAL", "", contract.UpstreamFailure},
		{503, "UNAVAILABLE", "", contract.UpstreamFailure},
		{504, "DEADLINE_EXCEEDED", "", contract.UpstreamFailure},
		// 状态名认不出：按 HTTP 状态码（[SDK] raise_error：4xx ClientError、5xx ServerError）
		{409, "ABORTED", "", contract.UpstreamBadRequest},
		{501, "UNIMPLEMENTED", "", contract.UpstreamFailure},
		{403, "", "", contract.UpstreamPermission},
		{0, "", "", contract.UpstreamFailure},
	} {
		if got := classify(c.http, c.status, "m", c.reason).Class; got != c.want {
			t.Errorf("%d %s %s → %v, want %v", c.http, c.status, c.reason, got, c.want)
		}
	}
}

func TestErrorBodyShapes(t *testing.T) {
	for _, c := range []struct {
		name, body      string
		code            int
		status, message string
	}{
		// [E] test_constructor_code_none_error_in_json_code_in_error
		{"nested", `{"error":{"code":400,"message":"error message","status":"INVALID_ARGUMENT"}}`, 400, "INVALID_ARGUMENT", "error message"},
		// [E] test_constructor_code_none_error_in_json_code_outside_error：顶层 code 优先
		{"code outside", `{"code":400,"error":{"code":500,"message":"error message","status":"INVALID_ARGUMENT"}}`, 400, "INVALID_ARGUMENT", "error message"},
		// [E] test_constructor_error_in_json_status_outside_error：顶层 status 优先
		{"status outside", `{"status":"OUTER_INVALID_ARGUMENT_STATUS","error":{"code":400,"message":"error message","status":"INNER_INVALID_ARGUMENT_STATUS"}}`, 400, "OUTER_INVALID_ARGUMENT_STATUS", "error message"},
		// [E] test_constructor_error_in_json_message_outside_error：顶层 message 优先
		{"message outside", `{"message":"OUTER_ERROR_MESSAGE","error":{"code":400,"message":"INNER_ERROR_MESSAGE","status":"INVALID_ARGUMENT"}}`, 400, "INVALID_ARGUMENT", "OUTER_ERROR_MESSAGE"},
		// [E] test_constructor_error_not_in_json：没有 error 外壳
		{"flat", `{"message":"error message","status":"INVALID_ARGUMENT","code":400}`, 400, "INVALID_ARGUMENT", "error message"},
		// [SDK] APIError.__init__：只有一个元素的数组拆开（取值是构造的）
		{"array", `[{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}]`, 429, "RESOURCE_EXHAUSTED", "quota"},
	} {
		code, status, msg, _, ok := errorBody([]byte(c.body))
		if !ok || code != c.code || status != c.status || msg != c.message {
			t.Errorf("%s: %d %q %q ok=%v", c.name, code, status, msg, ok)
		}
	}
	// 构造：无效 API key 的错误体（ErrorInfo.reason 取值见 googleapis google/api/error_reason.proto）。
	body := `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT",
	  "details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}]}}`
	if ue := bodyError(0, []byte(body)); ue.Class != contract.UpstreamAuth || ue.Status != 400 || ue.Code != "INVALID_ARGUMENT" {
		t.Errorf("API_KEY_INVALID: %+v", ue)
	}
	// 不是错误体的消息（[T] 的 goAway 回包）不能被当成错误。
	if _, _, _, _, ok := errorBody([]byte(`{"goAway": {"timeLeft": "10s"}}`)); ok {
		t.Error("goAway parsed as error body")
	}
}

func TestCloseError(t *testing.T) {
	for _, c := range []struct {
		code   websocket.StatusCode
		reason string
		class  contract.ErrorClass
		vcode  string
	}{
		// [E] test_raise_for_websocket_connection_closed_error 的关闭码和原因
		{1007, "At most one response modality can be specified in the setup request. To enable simultaneous transcription and audio output,", contract.UpstreamBadRequest, "ws_close_1007"},
		// 以下关闭原因是构造的：原因里有规范状态名时以它为准
		{1011, "RESOURCE_EXHAUSTED: quota exceeded", contract.UpstreamRateLimit, "RESOURCE_EXHAUSTED"},
		{1008, "PERMISSION_DENIED", contract.UpstreamPermission, "PERMISSION_DENIED"},
		{1008, "policy", contract.UpstreamPermission, "ws_close_1008"},
		{1011, "Internal error encountered.", contract.UpstreamFailure, "ws_close_1011"},
		{1013, "", contract.UpstreamRateLimit, "ws_close_1013"},
	} {
		ue := closeError(websocket.CloseError{Code: c.code, Reason: c.reason})
		if ue == nil || ue.Class != c.class || ue.Code != c.vcode || !strings.Contains(ue.Message, c.reason) {
			t.Errorf("%d %q → %+v", c.code, c.reason, ue)
		}
	}
	if ue := closeError(websocket.CloseError{Code: websocket.StatusNormalClosure}); ue != nil {
		t.Errorf("1000 should not be an upstream error: %+v", ue)
	}
}

func TestSessionCloseClassified(t *testing.T) {
	// 服务端在 setup 之后带原因关闭（[E] 的 1007 样例）：Run 返回归好类的 UpstreamError。
	srv := wsfake.NewClosing(t, nil, reply(nil), func(msg map[string]any) bool { _, ok := msg["setup"]; return ok },
		1007, "At most one response modality can be specified in the setup request.")
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", "k"), `{}`)
	err := s.wait(t)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamBadRequest || !strings.Contains(err.Error(), "response modality") {
		t.Fatalf("err = %v", err)
	}
}

func TestErrorMessageMidSession(t *testing.T) {
	// [SDK] live.py：认不出字段的消息当错误体。错误体是构造的（形状同 [E]）。
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": {`{"error":{"code":429,"message":"You exceeded your current quota.","status":"RESOURCE_EXHAUSTED"}}`}}), nil)
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", "k"), `{}`)
	err := s.wait(t)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamRateLimit || ue.Code != "RESOURCE_EXHAUSTED" || ue.Status != 429 {
		t.Fatalf("err = %v", err)
	}
}

func TestDialError(t *testing.T) {
	// 握手被拒：错误体是构造的（形状同 [E]，取值见 errors.go 的 [RPC]）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":403,"message":"Method doesn't allow unregistered callers.","status":"PERMISSION_DENIED"}}`)
	}))
	defer srv.Close()
	m, _ := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"gemini-3.1-flash-live-preview","endpoint":%q,"api_key":"k"}`, srv.URL)))
	err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex, In: make(chan contract.Frame), Out: wsfake.NewSink(), Report: func(contract.Usage) {}})
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission || ue.Status != 403 || ue.Code != "PERMISSION_DENIED" {
		t.Fatalf("err = %v", err)
	}
}

func TestTurnEnds(t *testing.T) {
	events := []string{
		// [R] test_receive_server_content_with_turn_reason 的回包：NEED_MORE_INPUT 按正常结束。
		`{"serverContent": {"modelTurn": {"parts": [{"text": "Please provide more details."}]}, "turnComplete": true, "turnCompleteReason": "NEED_MORE_INPUT", "waitingForInput": true}}`,
		// 以下是构造的（字段名见 [SDK] types.py LiveServerContent；顺序按 https://ai.google.dev/api/live.md.txt：
		// 打断时 interrupted → turnComplete，正常时 generationComplete → turnComplete）。
		`{"serverContent": {"outputTranscription": {"text": "Sure, let me"}}}`,
		`{"serverContent": {"interrupted": true}}`,
		turnComplete,
		`{"serverContent": {"modelTurn": {"parts": [{"text": "Hello."}]}}}`,
		`{"serverContent": {"generationComplete": true}}`,
		turnComplete,
		`{"serverContent": {"turnComplete": true, "turnCompleteReason": "PROHIBITED_INPUT_CONTENT"}}`,
		`{"serverContent": {"modelTurn": {"parts": [{"text": "x"}]}, "turnComplete": true, "turnCompleteReason": "MALFORMED_FUNCTION_CALL"}}`,
		turnComplete, // 空的：不算一轮
	}
	srv := wsfake.New(t, nil, reply(map[string][]string{"setup": events}), nil)
	s := start(t, cfg(srv, "gemini-3.1-flash-live-preview", "k"), `{}`)
	s.out.WaitFor(t, func(f contract.Frame) bool {
		te, ok := contract.ParseTurnEnd(f)
		return ok && te.Code == "MALFORMED_FUNCTION_CALL"
	})
	close(s.in)
	if err := s.wait(t); err != nil {
		t.Fatal(err)
	}
	want := []contract.TurnEnd{
		{Reason: contract.TurnStop, Code: "NEED_MORE_INPUT"},
		{Reason: contract.TurnInterrupted, Code: "interrupted"},
		{Reason: contract.TurnStop, Code: "turnComplete"},
		{Reason: contract.TurnContentFilter, Code: "PROHIBITED_INPUT_CONTENT"},
		{Reason: contract.TurnError, Code: "MALFORMED_FUNCTION_CALL"},
	}
	if got := s.out.TurnEnds(); !reflect.DeepEqual(got, want) {
		t.Errorf("turn ends:\n got %+v\nwant %+v", got, want)
	}
}
