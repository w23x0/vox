package gemini

// 上游错误分类和结束原因。**仅对照文档 / SDK，未真测。**
//
// 出处（2026-12-06 取）：
//
//	[SDK] google-genai 3.7.0：errors.py 的 APIError（status / message / code 先取顶层，再取 error.*；
//	      raise_error：4xx → ClientError，5xx → ServerError）；live.py 的 AsyncSession._receive
//	      （WebSocket 被关时用关闭码和关闭原因构造 APIError；收到的消息认不出任何字段时当错误体抛 APIError）；
//	      types.py 的 LiveServerContent（turn_complete / interrupted / generation_complete / turn_complete_reason）
//	      与 TurnCompleteReason 枚举；tests/errors/test_api_error.py（错误体样例）、
//	      tests/live/test_live_response.py（turnCompleteReason 样例）。
//	[LIVE] https://ai.google.dev/api/live.md.txt 的 BidiGenerateContentServerContent（字段含义与先后顺序）。
//	[RPC]  googleapis google/rpc/code.proto（规范状态名与 HTTP 状态码的对应）、google/api/error_reason.proto
//	      （ErrorInfo.reason 的 API_KEY_INVALID）。
//	[TS]   https://ai.google.dev/gemini-api/docs/troubleshooting.md.txt（429 RESOURCE_EXHAUSTED、503 UNAVAILABLE
//	      可重试；400 / 403 别重试）。
//	[ERR]  https://ai.google.dev/gemini-api/docs/api-errors.md.txt（failed_precondition：前置条件不满足，如未开通计费）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
)

// statusClass：Google API 错误体里的 status（google.rpc.Code 的规范名）→ 类别。
// 没列的（CANCELLED、UNKNOWN、ABORTED、DATA_LOSS、UNIMPLEMENTED、ALREADY_EXISTS…）按 HTTP 状态码归，见 classify。
var statusClass = map[string]contract.ErrorClass{
	"INVALID_ARGUMENT": contract.UpstreamBadRequest, // 400
	"OUT_OF_RANGE":     contract.UpstreamBadRequest, // 400
	// 400，但 [ERR] 说它表示前置条件不满足（例：未开通计费），要去核对计费状态：
	// 重试没用、得去控制台处理，和 dashscope 的欠费一样归「无权使用」。这是我们的判断，不是 SDK 的映射。
	"FAILED_PRECONDITION": contract.UpstreamPermission,
	"UNAUTHENTICATED":     contract.UpstreamAuth,       // 401
	"PERMISSION_DENIED":   contract.UpstreamPermission, // 403
	"NOT_FOUND":           contract.UpstreamNotFound,   // 404
	"RESOURCE_EXHAUSTED":  contract.UpstreamRateLimit,  // 429：[TS] 可退避重试
	"INTERNAL":            contract.UpstreamFailure,    // 500
	"UNAVAILABLE":         contract.UpstreamFailure,    // 503
	"DEADLINE_EXCEEDED":   contract.UpstreamFailure,    // 504
}

// classify 归类。httpStatus：握手被拒时的 HTTP 状态码，或错误体里的数字 code；0 = 没有。
// reason 是错误体 details 里 ErrorInfo 的 reason（可以为空）。
func classify(httpStatus int, status, msg, reason string) *contract.UpstreamError {
	e := &contract.UpstreamError{Status: httpStatus, Code: status, Message: msg}
	// Gemini API 对无效 API key 回 400 INVALID_ARGUMENT + ErrorInfo.reason = API_KEY_INVALID（[RPC] error_reason.proto），
	// 按状态名会落成参数错误，这里先认出来归鉴权。
	if reason == "API_KEY_INVALID" {
		e.Class = contract.UpstreamAuth
		if e.Code == "" {
			e.Code = reason
		}
		return e
	}
	if c, ok := statusClass[status]; ok {
		e.Class = c
		return e
	}
	switch {
	case httpStatus == http.StatusUnauthorized:
		e.Class = contract.UpstreamAuth
	case httpStatus == http.StatusForbidden:
		e.Class = contract.UpstreamPermission
	case httpStatus == http.StatusNotFound:
		e.Class = contract.UpstreamNotFound
	case httpStatus == http.StatusTooManyRequests:
		e.Class = contract.UpstreamRateLimit
	case httpStatus >= 400 && httpStatus < 500:
		e.Class = contract.UpstreamBadRequest
	default:
		e.Class = contract.UpstreamFailure
	}
	return e
}

// apiError 是 Google API 错误体（[SDK] errors.py：status / message / code 先看顶层，再看 error.*）。
type apiError struct {
	Code    any    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
	Details []struct {
		Type   string `json:"@type"`
		Reason string `json:"reason"`
	} `json:"details"`
}

func (a *apiError) num() int {
	if f, ok := a.Code.(float64); ok {
		return int(f)
	}
	return 0
}

// errorBody 解析错误体。ok 表示解出了 status / message / code 中的至少一项。
// [SDK] 还认「只有一个元素的数组」包着的错误体（APIError.__init__），一并处理。
func errorBody(body []byte) (code int, status, msg, reason string, ok bool) {
	var outer struct {
		apiError
		Error *apiError `json:"error"`
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if json.Unmarshal(body, &arr) == nil && len(arr) == 1 {
			body = arr[0]
		}
	}
	if json.Unmarshal(body, &outer) != nil {
		return 0, "", trimmed, "", false
	}
	top, in := outer.apiError, outer.Error
	if in == nil {
		in = &apiError{}
	}
	status, msg, code = firstNonEmpty(top.Status, in.Status), firstNonEmpty(top.Message, in.Message), top.num()
	if code == 0 {
		code = in.num()
	}
	for _, d := range append(top.Details, in.Details...) {
		if strings.HasSuffix(d.Type, "google.rpc.ErrorInfo") && d.Reason != "" {
			reason = d.Reason
			break
		}
	}
	return code, status, msg, reason, status != "" || msg != "" || code != 0
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// bodyError 把错误体归好类。httpStatus 为 0 时用错误体里的数字 code。
func bodyError(httpStatus int, body []byte) *contract.UpstreamError {
	code, status, msg, reason, _ := errorBody(body)
	if httpStatus == 0 {
		httpStatus = code
	}
	return classify(httpStatus, status, msg, reason)
}

// dialError 把 WebSocket 握手失败整理成错误：有 HTTP 响应时按状态码和错误体归类
// （coder/websocket 约定 resp.Body 最多可读 1 KiB）。请求头里的密钥不会出现在这里。
func dialError(err error, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("gemini: connect: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("gemini: connect: %w", bodyError(resp.StatusCode, body))
}

// —— WebSocket 关闭码 ——
//
// Live API 出错时服务端直接关连接，错误说明放在关闭原因里（[SDK] live.py 把关闭码当 APIError.code、关闭原因当
// 错误体，不再解析）。Google 的文档没写 Live 用哪些关闭码，所以：
//
//  1. 关闭原因里出现 google.rpc 规范状态名（如 RESOURCE_EXHAUSTED）就按 statusClass 归；
//  2. 否则按 RFC 6455 §7.4.1 的关闭码含义（[SDK] tests/errors/test_api_error.py 有一条 Live 的样例：
//     1007 + 「At most one response modality can be specified in the setup request…」，是参数错误，和这里一致）：
//     1007（数据与消息类型不符）、1009（消息太大）→ 参数错误；1008（违反策略）→ 无权使用；
//     1013（稍后再试）→ 限流；1001、1011、1012 → 上游故障；
//  3. 其余（1000、1005、1006…）没有可依的错误信息，不包成 UpstreamError（契约：按上游故障处理）。
var closeClass = map[websocket.StatusCode]contract.ErrorClass{
	websocket.StatusInvalidFramePayloadData: contract.UpstreamBadRequest,
	websocket.StatusMessageTooBig:           contract.UpstreamBadRequest,
	websocket.StatusPolicyViolation:         contract.UpstreamPermission,
	websocket.StatusTryAgainLater:           contract.UpstreamRateLimit,
	websocket.StatusGoingAway:               contract.UpstreamFailure,
	websocket.StatusInternalError:           contract.UpstreamFailure,
	websocket.StatusServiceRestart:          contract.UpstreamFailure,
}

var rpcName = regexp.MustCompile(`\b[A-Z]+(?:_[A-Z]+)+\b|\b(?:INTERNAL|UNAVAILABLE|UNAUTHENTICATED)\b`)

// closeError 把服务端关闭连接归类；认不出时返回 nil。
func closeError(ce websocket.CloseError) *contract.UpstreamError {
	for _, name := range rpcName.FindAllString(ce.Reason, -1) {
		if c, ok := statusClass[name]; ok {
			return &contract.UpstreamError{Class: c, Code: name, Message: closeText(ce)}
		}
	}
	if c, ok := closeClass[ce.Code]; ok {
		return &contract.UpstreamError{Class: c, Code: fmt.Sprintf("ws_close_%d", int(ce.Code)), Message: closeText(ce)}
	}
	return nil
}

func closeText(ce websocket.CloseError) string {
	return strings.TrimSpace(fmt.Sprintf("%d %s", int(ce.Code), ce.Reason))
}

// readError 把读错误整理成交给调用方的错误。goAway 非空时附上「服务端先发过 goAway」。
func readError(err error, goAway string) error {
	var suffix string
	if goAway != "" {
		suffix = fmt.Sprintf(" (server sent goAway, time left %s; session resumption is not implemented)", goAway)
	}
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		if ue := closeError(ce); ue != nil {
			return fmt.Errorf("gemini: connection closed by server: %w%s", ue, suffix)
		}
		return fmt.Errorf("gemini: connection closed by server: %s%s", closeText(ce), suffix)
	}
	return fmt.Errorf("gemini: receive: %w%s", err, suffix)
}

// —— 结束原因 ——

// turnEnd 把一轮的结束换成契约的结束原因。interrupted = 这一轮收到过 serverContent.interrupted；
// reason = turnComplete 那条消息里的 turnCompleteReason（[SDK] types.py TurnCompleteReason）。
//
// [LIVE]：被打断时没有 generationComplete，走 interrupted → turnComplete；正常时 generationComplete → turnComplete
// （模型按实时播放节奏时两者之间会隔一段）。turnCompleteReason 跟着 turnComplete 来，所以 turn_end 统一在
// turnComplete 发。Live 协议没有「达到输出长度上限」的标志（TurnCompleteReason 里没有 MAX_TOKENS），
// 所以 Gemini 的 turn_end 不会报 length。
func turnEnd(interrupted bool, reason string) contract.TurnEnd {
	if interrupted {
		return contract.TurnEnd{Reason: contract.TurnInterrupted, Code: "interrupted"}
	}
	switch {
	case reason == "", reason == "TURN_COMPLETE_REASON_UNSPECIFIED":
		return contract.TurnEnd{Reason: contract.TurnStop, Code: firstNonEmpty(reason, "turnComplete")}
	case reason == "NEED_MORE_INPUT": // 模型在等用户接着说，这一轮照常结束
		return contract.TurnEnd{Reason: contract.TurnStop, Code: reason}
	case reason == "MALFORMED_FUNCTION_CALL", reason == "MAX_REGENERATION_REACHED":
		return contract.TurnEnd{Reason: contract.TurnError, Code: reason}
	case filterReasons[reason]:
		return contract.TurnEnd{Reason: contract.TurnContentFilter, Code: reason}
	default: // 枚举里以后新增的值
		return contract.TurnEnd{Reason: contract.TurnStop, Code: reason}
	}
}

// filterReasons：TurnCompleteReason 里表示「被安全 / 内容策略拦下」的取值（[SDK] types.py，逐条照抄）。
// RESPONSE_REJECTED（「The response is rejected by the model」，模型拒答）也算：兼容格式里拒答都映射成
// content_filter / refusal。
var filterReasons = map[string]bool{
	"RESPONSE_REJECTED": true, "PROHIBITED_INPUT_CONTENT": true, "IMAGE_PROHIBITED_INPUT_CONTENT": true,
	"INPUT_TEXT_CONTAIN_PROMINENT_PERSON_PROHIBITED": true, "INPUT_IMAGE_CELEBRITY": true,
	"INPUT_IMAGE_PHOTO_REALISTIC_CHILD_PROHIBITED": true, "INPUT_TEXT_NCII_PROHIBITED": true, "INPUT_OTHER": true,
	"INPUT_IP_PROHIBITED": true, "BLOCKLIST": true, "UNSAFE_PROMPT_FOR_IMAGE_GENERATION": true,
	"GENERATED_IMAGE_SAFETY": true, "GENERATED_CONTENT_SAFETY": true, "GENERATED_AUDIO_SAFETY": true,
	"GENERATED_VIDEO_SAFETY": true, "GENERATED_CONTENT_PROHIBITED": true, "GENERATED_CONTENT_BLOCKLIST": true,
	"GENERATED_IMAGE_PROHIBITED": true, "GENERATED_IMAGE_CELEBRITY": true,
	"GENERATED_IMAGE_PROMINENT_PEOPLE_DETECTED_BY_REWRITER": true, "GENERATED_IMAGE_IDENTIFIABLE_PEOPLE": true,
	"GENERATED_IMAGE_MINORS": true, "OUTPUT_IMAGE_IP_PROHIBITED": true, "GENERATED_OTHER": true,
}
