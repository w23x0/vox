package contract

import (
	"encoding/json"
	"fmt"
)

// CtlTurnEnd：模型 → 订阅者，「这一轮输出说完了」，Data 是 TurnEnd 的 JSON（可以为空，等于正常结束）。
//
// 一轮 = 模型对一次输入（一个问题、一句被断出来的话）的完整回答。driver 在这一轮最后一帧输出之后发它：
//
//   - Unary / ServerStream：只有一轮，在 Run 正常返回前发一次。出错时直接返回 error，不发。
//   - Duplex：每轮结束各发一次，会话继续。某一轮失败而会话还活着时发 Reason = TurnError。
//
// 它只是边界和原因，不带内容，所以没有它也不影响正确性：不发的 driver（老 driver、自己不知道边界的模型）
// 照样能用，网关退回自己猜（比如 Realtime 兼容接口按「安静 1 秒」收尾），HTTP 兼容接口按正常结束算。
// 发了就要如实：被长度上限截断报 TurnLength，别报 TurnStop——客户端靠它决定要不要「继续写」。
const CtlTurnEnd = "turn_end"

// TurnEnd 是 CtlTurnEnd 的载荷。
type TurnEnd struct {
	Reason string `json:"reason"`
	// Code 是上游的原始原因或错误码（如 dashscope 的 finish_reason、response.status、InternalError），
	// 只用于排查和透传，网关按 Reason 做映射。
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"` // 人读的说明，TurnError 时是错误信息
}

// 结束原因。新增取值前先想清楚各兼容格式怎么映射；不认识的 Reason 网关一律按 TurnStop 处理。
const (
	TurnStop          = "stop"           // 正常说完（含命中 stop 序列）
	TurnLength        = "length"         // 达到输出长度上限（max_tokens），话没说完
	TurnContentFilter = "content_filter" // 被内容审核拦截，输出到此为止
	TurnInterrupted   = "interrupted"    // 被打断（CtlInterrupt、用户插话、上游取消）
	TurnError         = "error"          // 这一轮出错；Duplex 下会话仍可继续
)

// Frame 把 TurnEnd 装进一个控制帧。
func (t TurnEnd) Frame() Frame {
	b, _ := json.Marshal(t) // 只有字符串字段，不会失败
	return Control(CtlTurnEnd, b)
}

// EndTurn 构造一个只带原因的 CtlTurnEnd 帧。
func EndTurn(reason string) Frame { return TurnEnd{Reason: reason}.Frame() }

// ParseTurnEnd 解析 CtlTurnEnd 帧。f 不是 CtlTurnEnd 时 ok 为 false；载荷为空或解不开时按 TurnStop。
func ParseTurnEnd(f Frame) (t TurnEnd, ok bool) {
	if !f.IsControl(CtlTurnEnd) {
		return TurnEnd{}, false
	}
	if len(f.Data) > 0 {
		_ = json.Unmarshal(f.Data, &t)
	}
	if t.Reason == "" {
		t.Reason = TurnStop
	}
	return t, true
}

// UpstreamError 是上游（模型厂商）拒绝或失败时 driver 交出的错误。
//
// 厂商的错误码五花八门，driver 按厂商自己的说明归成 Class，网关只看 Class 选 HTTP 状态码，
// 同时把厂商错误码（Code）原样带给客户端——「Arrearage」比「502 Bad Gateway」有用得多。
// 网络不通、读流中断这类没有厂商错误码的失败不用包成它，网关默认按上游故障（502）处理。
// driver 可以用 fmt.Errorf("dashscope: %w", ue) 加前缀，网关用 errors.As 取出。
type UpstreamError struct {
	Class   ErrorClass
	Status  int    // 上游 HTTP 状态码；WebSocket 事件里报的错为 0
	Code    string // 厂商错误码，如 Arrearage、InvalidParameter
	Message string // 厂商给的说明
}

func (e *UpstreamError) Error() string {
	s := "upstream " + e.Class.String()
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Status != 0 {
		s += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// ErrorClass 是上游错误的分类，决定网关回给客户端的状态码。
type ErrorClass uint8

const (
	UpstreamFailure       ErrorClass = iota // 上游 5xx、超时或无法归类：不是客户端的错（502）
	UpstreamBadRequest                      // 参数不被上游接受（400）
	UpstreamAuth                            // 上游不认 Vox 配置的密钥（401）
	UpstreamPermission                      // 无权使用，含欠费（403）：重试没用，得去厂商控制台处理
	UpstreamNotFound                        // 上游没有这个模型（404）
	UpstreamContentFilter                   // 内容审核拦截（400）
	UpstreamRateLimit                       // 限流、并发或额度上限（429）：等一等可以重试
)

var classNames = [...]string{
	UpstreamFailure: "failure", UpstreamBadRequest: "bad_request", UpstreamAuth: "auth",
	UpstreamPermission: "permission", UpstreamNotFound: "not_found",
	UpstreamContentFilter: "content_filter", UpstreamRateLimit: "rate_limit",
}

func (c ErrorClass) String() string {
	if int(c) < len(classNames) {
		return classNames[c]
	}
	return "unknown"
}
