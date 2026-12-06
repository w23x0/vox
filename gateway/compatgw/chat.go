package compatgw

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/w23x0/Vox/contract"
)

// OpenAI Chat Completions。
//
// 认领的字段：model、messages（content 是字符串或文本片段数组）、stream、stream_options.include_usage。
// 其余字段（temperature、max_tokens、response_format……）原样作为 Params 交给 driver——
// 参数名本来就是 driver 那套，没必要逐个列。
// 但会改变语义、而 Vox 还做不到的字段先拦下回 400：工具调用（driver 拿不回 tool_calls）、
// 多候选 n>1（只回第一个）、logprobs、音频输出。

var chatDialect = dialect{parse: parseChat, fail: writeOpenAIError}

func parseChat(body []byte) (call, reply, error) {
	f, err := decodeFields(body)
	if err != nil {
		return call{}, nil, err
	}
	var c call
	var msgs []chatMessage
	var opts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	_, e1 := f.take("model", &c.Model)
	_, e2 := f.take("messages", &msgs)
	_, e3 := f.take("stream", &c.Stream)
	_, e4 := f.take("stream_options", &opts)
	noTools := "tool calling is not supported yet"
	if err := firstErr(e1, e2, e3, e4,
		f.rejectUnless("tools", isEmptyArray, noTools),
		f.rejectUnless("functions", isEmptyArray, noTools),
		f.rejectUnless("tool_choice", isOneOf("none", "auto"), noTools),
		f.rejectUnless("function_call", isOneOf("none", "auto"), noTools),
		f.rejectUnless("n", isJSON("1"), "only one choice is returned"),
		f.rejectUnless("logprobs", isJSON("false"), "logprobs are not available"),
		f.rejectUnless("top_logprobs", func(json.RawMessage) bool { return false }, "logprobs are not available"),
		f.rejectUnless("audio", func(json.RawMessage) bool { return false }, "audio output is not supported"),
		f.rejectUnless("modalities", isJSON(`["text"]`), "only text output is supported"),
	); err != nil {
		return call{}, nil, err
	}
	f.drop("parallel_tool_calls") // 没有工具时无意义
	if c.Model == "" {
		return call{}, nil, badRequest("model is required")
	}
	for i, m := range msgs {
		cm, err := m.toContract()
		if err != nil {
			return call{}, nil, badRequest("messages[%d]: %v", i, err)
		}
		c.Messages = append(c.Messages, cm)
	}
	if len(f) > 0 {
		c.Params = map[string]any{}
		for k, v := range f {
			var x any
			_ = json.Unmarshal(v, &x) // 来自整体已成功解码的 JSON，不会失败
			c.Params[k] = x
		}
	}
	return c, &chatReply{includeUsage: opts.IncludeUsage}, nil
}

// isJSON 判断取值在语义上等于给定的 JSON（忽略空白）。
func isJSON(want string) func(json.RawMessage) bool {
	var w any
	_ = json.Unmarshal([]byte(want), &w)
	wb, _ := json.Marshal(w)
	return func(b json.RawMessage) bool {
		var v any
		if json.Unmarshal(b, &v) != nil {
			return false
		}
		vb, _ := json.Marshal(v)
		return string(vb) == string(wb)
	}
}

// chatMessage 是 OpenAI 的一条消息。content 可能是字符串、片段数组或 null，先按原样收下。
type chatMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
}

func (m chatMessage) toContract() (contract.Message, error) {
	role, err := normRole(m.Role, contract.RoleSystem, contract.RoleUser, contract.RoleAssistant, contract.RoleTool)
	if err != nil {
		return contract.Message{}, err
	}
	if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
		return contract.Message{}, errors.New("tool_calls are not supported yet")
	}
	parts, err := parseContent(m.Content, "text")
	if err != nil {
		return contract.Message{}, err
	}
	return contract.Message{Role: role, Content: parts}, nil
}

type chatReply struct {
	includeUsage bool
	m            meta
}

func (r *chatReply) id() string { return "chatcmpl-" + r.m.ID }

// chatFinish 是 Chat Completions 的 finish_reason：stop / length / content_filter（OpenAI 的取值）。
func chatFinish(t contract.TurnEnd) string {
	switch t.Reason {
	case contract.TurnLength, contract.TurnContentFilter:
		return t.Reason
	default:
		return "stop"
	}
}

func (r *chatReply) unary(w http.ResponseWriter, m meta, text string, u *contract.Usage, end contract.TurnEnd) {
	r.m = m
	resp := map[string]any{
		"id": r.id(), "object": "chat.completion", "created": m.Created.Unix(), "model": m.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": text},
			"finish_reason": chatFinish(end),
		}},
	}
	if u != nil {
		resp["usage"] = chatUsage(*u)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *chatReply) chunk(delta map[string]string, finish *string) map[string]any {
	return map[string]any{
		"id": r.id(), "object": "chat.completion.chunk", "created": r.m.Created.Unix(), "model": r.m.Model,
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func (r *chatReply) begin(e *events, m meta) {
	r.m = m
	e.send("", r.chunk(map[string]string{"role": "assistant", "content": ""}, nil))
}

func (r *chatReply) delta(e *events, text string) {
	e.send("", r.chunk(map[string]string{"content": text}, nil))
}

func (r *chatReply) end(e *events, u *contract.Usage, end contract.TurnEnd) {
	finish := chatFinish(end)
	e.send("", r.chunk(map[string]string{}, &finish))
	if u != nil && r.includeUsage {
		e.send("", map[string]any{
			"id": r.id(), "object": "chat.completion.chunk", "created": r.m.Created.Unix(), "model": r.m.Model,
			"choices": []any{}, "usage": chatUsage(*u),
		})
	}
	if e.err == nil {
		_, e.err = fmt.Fprint(e.w, "data: [DONE]\n\n")
		_ = e.rc.Flush()
	}
}

// abort：官方 SDK 看到带 error 的 data 会抛异常。
func (r *chatReply) abort(e *events, err error) {
	status, code := classify(err)
	e.send("", map[string]any{"error": openAIErrorBody(status, code, err.Error())})
}

// chatUsage 按 OpenAI 的口径写 usage：prompt_tokens / completion_tokens 是总数，details 是其中的细分。
func chatUsage(u contract.Usage) map[string]any {
	return map[string]any{
		"prompt_tokens":     u.InputTokens,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      u.InputTokens + u.OutputTokens,
		"prompt_tokens_details": map[string]int64{
			"cached_tokens": u.CacheReadTokens,
			"audio_tokens":  u.InputAudioTokens,
		},
		"completion_tokens_details": map[string]int64{
			"reasoning_tokens": u.ReasoningTokens,
			"audio_tokens":     u.OutputAudioTokens,
		},
	}
}
