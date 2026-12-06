package dashscope

// 上游错误分类和结束原因。
//
// 错误码对照官方 SDK dashscope-sdk-python v2.1.5（commit 6ecd574）：
//
//	dashscope/errors.py         ErrorCode（服务端错误码）与 _WIRE_TO_PUBLIC（错误码 → 公开错误类别）；
//	                            error_from_status（先按错误码，认不出再按 HTTP 状态码）
//	dashscope/_error_registry.py 公开错误类别 → HTTP 状态码 / Anthropic 错误类型
//	specs/chat.yaml             ErrorResponse.code 的枚举
//
// 错误体的形状同样按 error_from_status：顶层 {"code","message"}（原生接口、WebSocket 网关层），
// 或 {"error":{"code","type","message"}}（OpenAI 兼容接口、Realtime 的 error 事件）。
//
// 兼容接口用 OpenAI 式的小写下划线拼法（invalid_api_key、data_inspection_failed），原生接口用驼峰
// （InvalidApiKey、DataInspectionFailed）。比较前统一转小写、去掉下划线，两种拼法落到同一条规则。

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/w23x0/Vox/contract"
)

// codeClass 是 SDK 的 _WIRE_TO_PUBLIC，键已归一化（小写、去下划线）。
var codeClass = map[string]contract.ErrorClass{
	"invalidapikey":              contract.UpstreamAuth,          // invalid_api_key → 401
	"accessdenied":               contract.UpstreamPermission,    // permission_denied → 403
	"accessdenied.unpurchased":   contract.UpstreamPermission,    // permission_denied → 403
	"invalidparameter":           contract.UpstreamBadRequest,    // invalid_request → 400
	"model.notexist":             contract.UpstreamNotFound,      // resource_not_found → 404
	"datainspectionfailed":       contract.UpstreamContentFilter, // content_policy_violation → 400
	"throttling":                 contract.UpstreamRateLimit,     // rate_limit_exceeded → 429
	"throttling.ratequota":       contract.UpstreamRateLimit,
	"throttling.allocationquota": contract.UpstreamRateLimit,
	"internalerror":              contract.UpstreamFailure, // internal_error → 500
	"serviceunavailable":         contract.UpstreamFailure, // service_unavailable → 503
	"gatewaytimeout":             contract.UpstreamFailure, // request_timeout → 504
	// SDK 原注释：欠费是「请求被拒」而不是「额度用完」，不能映射成可重试的 429。
	"arrearage": contract.UpstreamPermission,
	// 不在 SDK 表里，是我们的判断：实时接口网关层报的「免费额度用完且只允许用免费额度」，
	// 和欠费一样，重试没用，得去控制台改设置。
	"allocationquota.freetieronly": contract.UpstreamPermission,
}

// classify 按 SDK 的 error_from_status 归类：先看错误码，认不出再看 HTTP 状态码（status 为 0 表示没有，
// 比如 WebSocket 里的 error 事件），都没有就算上游故障。
func classify(status int, code, msg string) *contract.UpstreamError {
	e := &contract.UpstreamError{Status: status, Code: code, Message: msg}
	if c, ok := codeClass[strings.ReplaceAll(strings.ToLower(code), "_", "")]; ok {
		e.Class = c
		return e
	}
	switch {
	case status == http.StatusUnauthorized:
		e.Class = contract.UpstreamAuth
	case status == http.StatusForbidden:
		e.Class = contract.UpstreamPermission
	case status == http.StatusNotFound:
		e.Class = contract.UpstreamNotFound
	case status == http.StatusTooManyRequests:
		e.Class = contract.UpstreamRateLimit
	case status >= 400 && status < 500:
		e.Class = contract.UpstreamBadRequest
	default:
		e.Class = contract.UpstreamFailure
	}
	return e
}

// errorBody 解析上游的错误体（两种形状都认），规则同 SDK 的 error_from_status：顶层 code / message 优先，
// 其次 error.code（没有就用 error.type）/ error.message；error 不是对象时忽略。ok 表示解出了错误码或说明。
func errorBody(body []byte) (code, msg string, ok bool) {
	var b struct {
		Code    any             `json:"code"` // 个别网关回数字，只认字符串
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &b) != nil {
		return "", strings.TrimSpace(string(body)), false
	}
	code, _ = b.Code.(string)
	msg = b.Message
	var e struct {
		Code    any    `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if len(b.Error) > 0 && json.Unmarshal(b.Error, &e) == nil {
		if code == "" {
			code, _ = e.Code.(string)
		}
		if code == "" {
			code = e.Type
		}
		if msg == "" {
			msg = e.Message
		}
	}
	return code, msg, code != "" || msg != ""
}

// httpError 把非 200 的 HTTP 响应变成归好类的错误。
//
// 流式请求出错时，有的网关把错误体也写成 SSE（"data: {...}"），SDK 的 _sse_error_body 专门处理这种情况；
// 这里同样逐行找第一个带错误码的 data 行。
func httpError(status int, body []byte) error {
	code, msg, ok := errorBody(body)
	if !ok {
		for _, line := range strings.Split(string(body), "\n") {
			if d, isData := strings.CutPrefix(strings.TrimSpace(line), "data:"); isData {
				if c, m, found := errorBody([]byte(strings.TrimSpace(d))); found {
					code, msg = c, m
					break
				}
			}
		}
	}
	return classify(status, code, msg)
}

// finishReason 把兼容接口的 finish_reason 换成契约的结束原因。
// 百炼兼容接口的取值见 SDK tests/test_chat.py（stop、tool_calls）与 protocols/anthropic.py 的
// _STOP_REASON_MAP（max_tokens → length）；content_filter 是 OpenAI 的取值，百炼若回也认。
// 没给（null）按正常结束。认不出的值按正常结束，原值放进 Code。
func finishReason(raw string) contract.TurnEnd {
	switch raw {
	case "", "stop":
		return contract.TurnEnd{Reason: contract.TurnStop, Code: raw}
	case "length":
		return contract.TurnEnd{Reason: contract.TurnLength, Code: raw}
	case "content_filter":
		return contract.TurnEnd{Reason: contract.TurnContentFilter, Code: raw}
	default:
		return contract.TurnEnd{Reason: contract.TurnStop, Code: raw}
	}
}

// responseTurnEnd 把实时接口 response.done 里的 response.status / status_details 换成结束原因。
//
// 取值对照 SDK：tests/test_audio_omni_session.py（completed、cancelled + reason client_cancelled、
// failed + status_details.error.code）、examples/…/realtime_translation.py（status 为空或 completed 才算正常）。
// incomplete + reason（max_output_tokens / content_filter）是 OpenAI Realtime 的同名字段，
// 百炼的实时协议照它设计，SDK 里没有样例，按 OpenAI 的含义认。
func responseTurnEnd(status string, d *liveStatusDetails) contract.TurnEnd {
	switch status {
	case "", "completed":
		return contract.TurnEnd{Reason: contract.TurnStop, Code: status}
	case "cancelled":
		t := contract.TurnEnd{Reason: contract.TurnInterrupted, Code: status}
		if d != nil && d.Reason != "" {
			t.Code = d.Reason
		}
		return t
	case "failed":
		t := contract.TurnEnd{Reason: contract.TurnError, Code: status}
		if d != nil && d.Error != nil {
			t.Code, t.Message = d.Error.Code, d.Error.Message
		}
		return t
	case "incomplete":
		var reason string
		if d != nil {
			reason = d.Reason
		}
		switch reason {
		case "max_output_tokens":
			return contract.TurnEnd{Reason: contract.TurnLength, Code: reason}
		case "content_filter":
			return contract.TurnEnd{Reason: contract.TurnContentFilter, Code: reason}
		}
		return contract.TurnEnd{Reason: contract.TurnStop, Code: "incomplete:" + reason}
	default:
		return contract.TurnEnd{Reason: contract.TurnStop, Code: status}
	}
}

// liveStatusDetails 是 response.done 里的 response.status_details。
type liveStatusDetails struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
	Error  *struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}
