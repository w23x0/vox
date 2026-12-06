package openai

// 上游错误分类和结束原因。**仅对照文档 / SDK，未真测。**
//
// 出处（2026-12-06 取）：
//
//	[PY]  openai-python 3.65.0：_client.py 的 _make_status_error（按 HTTP 状态码分异常类：400 BadRequest、
//	      401 Authentication、403 PermissionDenied、404 NotFound、409 Conflict、422 UnprocessableEntity、
//	      429 RateLimit、≥500 InternalServer）；_exceptions.py 的 APIError（错误体取 body.get("error", body)，
//	      再取 code / type / message / param）；_streaming.py（SSE 流里 data 带 error 就抛 APIError）；
//	      types/chat/chat_completion.py（finish_reason 取值）；types/realtime/realtime_response_status.py
//	      （response.done 的 status_details.reason / error）；types/realtime/realtime_error_event.py（error 事件）。
//	[EC]  https://developers.openai.com/api/docs/guides/error-codes.md：各错误码含义，以及
//	      「Retrying billing, spend, or quota errors won't restore API access」。
//
// openai-python 自己只按 HTTP 状态码分类，不看错误码；我们先看错误码（[EC] 里列了含义的那些），
// 认不出再按 type，最后按状态码（和 [PY] 一致）。额度 / 账单类错误 OpenAI 回的是 429，但 [EC] 明说重试没用，
// 所以和 dashscope 的 Arrearage 一样归「无权使用」（403），不归可重试的 429。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
)

// codeClass：error.code → 类别（[EC]）。invalid_api_key、rate_limit_exceeded、model_not_found 三个码名 [EC] 没写出来
// （只写了对应的 401 / 429 / 404 含义），是 OpenAI 错误体里常见的取值；它们的状态码本来也落在同一类，列出来只是
// 让没有状态码的 WebSocket error 事件也能归对。
var codeClass = map[string]contract.ErrorClass{
	"invalid_api_key": contract.UpstreamAuth, // 401 Incorrect API key provided
	// 429，但 [EC]：「Retrying billing, spend, or quota errors won't restore API access」
	"insufficient_quota":                contract.UpstreamPermission,
	"credit_balance_exhausted":          contract.UpstreamPermission,
	"organization_spend_limit_exceeded": contract.UpstreamPermission,
	"project_spend_limit_exceeded":      contract.UpstreamPermission,
	"api_key_spend_limit_exceeded":      contract.UpstreamPermission,
	"organization_usage_limit_exceeded": contract.UpstreamPermission,
	"rate_limit_exceeded":               contract.UpstreamRateLimit,
	"slow_down":                         contract.UpstreamRateLimit, // 429 Slow down
	"server_is_overloaded":              contract.UpstreamFailure,   // 503 Model temporarily overloaded
	"model_not_found":                   contract.UpstreamNotFound,
}

// typeClass：error.type → 类别。只收确定的几个；invalid_request_error 太宽（401 的 invalid_api_key 也是它），
// 只在没有 HTTP 状态码时（WebSocket 的 error 事件）才用，见 classify。
var typeClass = map[string]contract.ErrorClass{
	"insufficient_quota":        contract.UpstreamPermission, // [EC]：账单类错误的 type 可能仍是 insufficient_quota
	"rate_limit_error":          contract.UpstreamRateLimit,
	"server_error":              contract.UpstreamFailure, // [PY] RealtimeError.type 的举例
	"service_unavailable_error": contract.UpstreamFailure,
}

// classify 归类上游错误。status 为 0 表示没有 HTTP 状态码（WebSocket 事件里报的错）。
func classify(status int, typ, code, msg string) *contract.UpstreamError {
	e := &contract.UpstreamError{Status: status, Code: code, Message: msg}
	if e.Code == "" {
		e.Code = typ // 没有 code 时把 type 当厂商错误码带出去，比空着有用
	}
	if c, ok := codeClass[code]; ok {
		e.Class = c
		return e
	}
	if c, ok := typeClass[typ]; ok {
		e.Class = c
		return e
	}
	switch { // [PY] _make_status_error
	case status == http.StatusUnauthorized:
		e.Class = contract.UpstreamAuth
	case status == http.StatusForbidden:
		e.Class = contract.UpstreamPermission
	case status == http.StatusNotFound:
		e.Class = contract.UpstreamNotFound
	case status == http.StatusTooManyRequests:
		e.Class = contract.UpstreamRateLimit
	case status >= 400 && status < 500: // 400、409、422 等
		e.Class = contract.UpstreamBadRequest
	case status == 0 && typ == "invalid_request_error":
		e.Class = contract.UpstreamBadRequest
	default:
		e.Class = contract.UpstreamFailure
	}
	return e
}

// apiError 是 OpenAI 的错误对象（[PY] APIError：code 可能不是字符串，按 str() 处理）。
type apiError struct {
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Message string `json:"message"`
	Param   any    `json:"param"`
}

func (a *apiError) code() string {
	switch c := a.Code.(type) {
	case nil:
		return ""
	case string:
		return c
	case float64:
		return fmt.Sprint(int64(c))
	default:
		return fmt.Sprint(c)
	}
}

func (a *apiError) classify(status int) *contract.UpstreamError {
	return classify(status, a.Type, a.code(), a.Message)
}

// errorBody 解析错误体：{"error":{…}}，或者错误对象本身（[PY] body.get("error", body)）。
// ok 表示解出了 type / code / message 中的至少一项。
func errorBody(body []byte) (a apiError, ok bool) {
	var outer struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &outer) != nil {
		return apiError{Message: strings.TrimSpace(string(body))}, false
	}
	inner := body
	if len(outer.Error) > 0 && string(outer.Error) != "null" {
		inner = outer.Error
	}
	if json.Unmarshal(inner, &a) != nil {
		return apiError{Message: strings.TrimSpace(string(body))}, false
	}
	return a, a.Type != "" || a.code() != "" || a.Message != ""
}

// httpError 把非 200 的 HTTP 响应（含 WebSocket 握手被拒）变成归好类的错误。
func httpError(status int, body []byte) error {
	a, _ := errorBody(body)
	return fmt.Errorf("openai: %w", a.classify(status))
}

// dialError 把 WebSocket 握手失败整理成错误：有 HTTP 响应时按状态码和错误体归类
// （coder/websocket 约定 resp.Body 最多可读 1 KiB）。请求头里的密钥不会出现在这里。
func dialError(err error, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("openai: connect: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("openai: connect: %w", httpError(resp.StatusCode, body))
}

// finishReason 把 Chat Completions 的 finish_reason 换成结束原因（取值见 [PY] chat_completion.py）。
// tool_calls / function_call 不会出现（我们不发 tools），出现了按正常结束，原值放进 Code；没给（null）也按正常结束。
func finishReason(raw string) contract.TurnEnd {
	switch raw {
	case "length":
		return contract.TurnEnd{Reason: contract.TurnLength, Code: raw}
	case "content_filter":
		return contract.TurnEnd{Reason: contract.TurnContentFilter, Code: raw}
	default:
		return contract.TurnEnd{Reason: contract.TurnStop, Code: raw}
	}
}

// statusDetails 是 response.done 的 response.status_details（[PY] realtime_response_status.py）。
type statusDetails struct {
	Type   string    `json:"type"`
	Reason string    `json:"reason"`
	Error  *apiError `json:"error"`
}

// responseTurnEnd 把 /v1/realtime 的 response.done 换成结束原因（[PY] realtime_response_status.py）：
//
//	completed                                completed → stop
//	cancelled  turn_detected / client_cancelled → interrupted（Code = reason）
//	incomplete max_output_tokens                → length
//	incomplete content_filter                   → content_filter
//	failed     error{type, code, message}       → error（Code = error.code，没有就 error.type）
func responseTurnEnd(status string, d *statusDetails) contract.TurnEnd {
	var reason string
	if d != nil {
		reason = d.Reason
	}
	switch status {
	case "cancelled":
		return contract.TurnEnd{Reason: contract.TurnInterrupted, Code: firstNonEmpty(reason, status)}
	case "incomplete":
		switch reason {
		case "max_output_tokens":
			return contract.TurnEnd{Reason: contract.TurnLength, Code: reason}
		case "content_filter":
			return contract.TurnEnd{Reason: contract.TurnContentFilter, Code: reason}
		}
		return contract.TurnEnd{Reason: contract.TurnStop, Code: "incomplete:" + reason}
	case "failed":
		t := contract.TurnEnd{Reason: contract.TurnError, Code: status}
		if d != nil && d.Error != nil {
			t.Code = firstNonEmpty(d.Error.code(), d.Error.Type, status)
			t.Message = d.Error.Message
		}
		return t
	default: // completed，或认不出的新取值
		return contract.TurnEnd{Reason: contract.TurnStop, Code: status}
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// —— WebSocket 的 error 事件：可恢复还是致命 ——
//
// [PY] realtime_error_event.py（与 API 参考 server-events 的 error 一节同文）：
// 「Most errors are recoverable and the session will stay open」。SDK 也不按错误码区分，只在没人处理 error
// 事件时抛异常。所以我们的规则是：
//
//   - 握手阶段（session.updated 之前）的 error：会话配置被拒，没法继续，致命（返回 UpstreamError）。
//   - 握手之后：error 事件本身不结束会话（可恢复）。response_cancel_not_active（我们发了 response.cancel
//     但 response 刚好已结束）直接忽略；其余的按契约发 TurnEnd{Reason: error}（「这一轮失败、会话还在」），
//     实时对话里有 response 正在进行时不发——那个 response 自己会以 response.done 收尾、带上结果。
//   - 是否致命看服务端接下来关不关连接：error 之后连接被服务端关掉，就把那条 error 归好类作为会话的结束原因
//     （比只报关闭码有用）。
//
// 关闭码本身 OpenAI 没有文档；openai-python 的 types/websocket_reconnection.py 把 1001/1005/1006/1011/1012/
// 1013/1015 视为值得重连。我们不重连（由调用方决定），没有 error 事件可依的关闭不包成 UpstreamError
// （契约：没有厂商错误码的失败按上游故障处理）。

// errorEvent 是两种 WebSocket 协议共用的 error 事件
// （https://developers.openai.com/api/reference/resources/realtime/server-events.md#error）。
type errorEvent = apiError

// ignorable 报告这个 error 事件是不是可以直接忽略。
func ignorable(e *errorEvent) bool { return e.code() == "response_cancel_not_active" }

// eventTurnEnd 是握手之后可恢复的 error 事件对应的 TurnEnd。
func eventTurnEnd(e *errorEvent) contract.TurnEnd {
	return contract.TurnEnd{Reason: contract.TurnError, Code: firstNonEmpty(e.code(), e.Type), Message: e.Message}
}

// closedError 是读连接出错时交给调用方的错误。last 是之前收到的最后一条 error 事件（可以为 nil）：
// 服务端在 error 之后关连接，说明那条错误是致命的，把它归好类返回。
func closedError(err error, last *errorEvent) error {
	var ce websocket.CloseError
	isClose := errors.As(err, &ce)
	if last != nil && isClose {
		return fmt.Errorf("openai: %w (then the server closed the connection: %d %s)", last.classify(0), ce.Code, ce.Reason)
	}
	if isClose {
		return fmt.Errorf("openai: connection closed by server: %d %s", ce.Code, ce.Reason)
	}
	return fmt.Errorf("openai: receive: %w", err)
}
