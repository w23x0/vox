package compatgw

import (
	"encoding/json"
	"net/http"

	"github.com/w23x0/Vox/contract"
)

// Anthropic Messages。
//
// 支持：model、messages（content 是字符串或 text 块数组）、system（字符串或 text 块数组）、
// max_tokens（必填，和 Anthropic 一致）、stream、temperature、top_p、top_k、stop_sequences。
// 「等于没开」的取值放行：tools: []、tool_choice: {type: none/auto}、thinking: {type: disabled}。
// 提示性质的字段忽略：metadata、service_tier；text 块上的 cache_control 也忽略（只影响上游缓存，不影响输出）。
// 其余一律 400。
//
// 令牌既认 Authorization: Bearer 也认 x-api-key（Anthropic SDK 的默认写法），见 gateway.Guard。
// stop_reason 按 driver 的结束原因：stop → end_turn，length → max_tokens，content_filter → refusal
// （Anthropic 用 refusal 表示「输出被安全机制拦下」）。命中 stop 序列也报 end_turn：上游只说 stop，分不出是哪一种。

var messagesDialect = dialect{parse: parseMessages, fail: writeAnthropicError}

func parseMessages(body []byte) (call, reply, error) {
	f, err := decodeFields(body)
	if err != nil {
		return call{}, nil, err
	}
	var c call
	var msgs []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	var system json.RawMessage
	var maxTokens json.Number
	c.Params = map[string]any{}
	_, e1 := f.take("model", &c.Model)
	_, e2 := f.take("messages", &msgs)
	_, e3 := f.take("system", &system)
	_, e4 := f.take("stream", &c.Stream)
	hasMax, e5 := f.take("max_tokens", &maxTokens)
	noTools := "tool use is not supported yet"
	if err := firstErr(e1, e2, e3, e4, e5,
		f.param("temperature", "temperature", c.Params),
		f.param("top_p", "top_p", c.Params),
		f.param("top_k", "top_k", c.Params),
		f.param("stop_sequences", "stop", c.Params),
		f.rejectUnless("tools", isEmptyArray, noTools),
		f.rejectUnless("tool_choice", isTypeOf("none", "auto"), noTools),
		f.rejectUnless("thinking", isTypeOf("disabled"), "extended thinking is not supported"),
	); err != nil {
		return call{}, nil, err
	}
	f.drop("metadata", "service_tier")
	if err := f.rest(); err != nil {
		return call{}, nil, err
	}
	if c.Model == "" {
		return call{}, nil, badRequest("model: field required")
	}
	if !hasMax {
		return call{}, nil, badRequest("max_tokens: field required")
	}
	n, err := maxTokens.Int64()
	if err != nil || n < 1 {
		return call{}, nil, badRequest("max_tokens: must be a positive integer")
	}
	c.Params["max_tokens"] = n
	if len(system) > 0 {
		parts, err := parseContent(system, "text")
		if err != nil {
			return call{}, nil, badRequest("system: %v", err)
		}
		c.Messages = append(c.Messages, contract.Message{Role: contract.RoleSystem, Content: parts})
	}
	for i, m := range msgs {
		if !oneOf(m.Role, contract.RoleUser, contract.RoleAssistant) {
			return call{}, nil, badRequest("messages.%d.role: must be user or assistant, got %q", i, m.Role)
		}
		parts, err := parseContent(m.Content, "text")
		if err != nil {
			return call{}, nil, badRequest("messages.%d: %v", i, err)
		}
		c.Messages = append(c.Messages, contract.Message{Role: m.Role, Content: parts})
	}
	return c, &messagesReply{}, nil
}

type messagesReply struct{ m meta }

func (r *messagesReply) id() string { return "msg_" + r.m.ID }

func (r *messagesReply) message(content []any, stop any, u map[string]int64) map[string]any {
	return map[string]any{
		"id": r.id(), "type": "message", "role": "assistant", "model": r.m.Model,
		"content": content, "stop_reason": stop, "stop_sequence": nil, "usage": u,
	}
}

// messagesUsage 按 Anthropic 的口径写 usage：input_tokens 不含缓存读写，
// 三者之和才是全部输入（OpenAI 的 prompt_tokens 则是含缓存的总数）。
func messagesUsage(u *contract.Usage) map[string]int64 {
	if u == nil {
		u = &contract.Usage{}
	}
	return map[string]int64{
		"input_tokens":                max(u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens, 0),
		"cache_creation_input_tokens": u.CacheWriteTokens,
		"cache_read_input_tokens":     u.CacheReadTokens,
		"output_tokens":               u.OutputTokens,
	}
}

func stopReason(t contract.TurnEnd) string {
	switch t.Reason {
	case contract.TurnLength:
		return "max_tokens"
	case contract.TurnContentFilter:
		return "refusal"
	default:
		return "end_turn"
	}
}

func (r *messagesReply) unary(w http.ResponseWriter, m meta, text string, u *contract.Usage, end contract.TurnEnd) {
	r.m = m
	content := []any{map[string]string{"type": "text", "text": text}}
	writeJSON(w, http.StatusOK, r.message(content, stopReason(end), messagesUsage(u)))
}

// 流式：事件名和 data 里的 type 相同。用量只在结束时才知道（上游最后才给），
// 所以 message_start 里填 0，真实数字放在 message_delta 里（SDK 会用它覆盖）。
func (r *messagesReply) begin(e *events, m meta) {
	r.m = m
	e.send("message_start", map[string]any{"type": "message_start", "message": r.message([]any{}, nil, messagesUsage(nil))})
	e.send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""},
	})
}

func (r *messagesReply) delta(e *events, text string) {
	e.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text},
	})
}

func (r *messagesReply) end(e *events, u *contract.Usage, end contract.TurnEnd) {
	e.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	e.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason(end), "stop_sequence": nil},
		"usage": messagesUsage(u),
	})
	e.send("message_stop", map[string]string{"type": "message_stop"})
}

// abort：Anthropic SDK 看到 error 事件会抛异常。
func (r *messagesReply) abort(e *events, err error) {
	status, _ := classify(err)
	e.send("error", anthropicError(status, err.Error()))
}

func anthropicError(status int, msg string) map[string]any {
	var typ string
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusNotFound:
		typ = "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		typ = "request_too_large"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status == http.StatusGatewayTimeout:
		typ = "timeout_error"
	case status >= 500:
		typ = "api_error"
	default:
		typ = "invalid_request_error"
	}
	return map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}}
}

func writeAnthropicError(w http.ResponseWriter, status int, _ string, msg string) {
	writeJSON(w, status, anthropicError(status, msg))
}
