package compatgw

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/w23x0/Vox/contract"
)

// OpenAI Responses。
//
// 支持：model、input（字符串，或 message 项数组，内容是 input_text / output_text 片段）、instructions、
// stream、max_output_tokens、temperature、top_p、metadata（原样回显）、store。
// 「等于没开」的取值放行：tools: []、tool_choice: none/auto、text.format: text、truncation: disabled。
// 只是提示、不影响输出的字段忽略：user、safety_identifier、prompt_cache_key、service_tier、
// parallel_tool_calls、stream_options。其余一律 400。
//
// 多轮：Vox 不存响应（见 ROADMAP「多轮对话建模」），所以响应里 store 一律是 false。
// previous_response_id 照规则映射成 Call.Thread；第一版内核不产生句柄，它总是「找不到」，
// 回 409 并提示客户端把完整历史放进 input 重发。

var responsesDialect = dialect{
	parse: parseResponses,
	fail: func(w http.ResponseWriter, status int, code, msg string) {
		if code == "thread_not_found" {
			msg = "previous_response_id cannot be resolved: Vox does not store responses (store is always false); " +
				"resend the full conversation in input"
		}
		writeOpenAIError(w, status, code, msg)
	},
}

func parseResponses(body []byte) (call, reply, error) {
	f, err := decodeFields(body)
	if err != nil {
		return call{}, nil, err
	}
	var c call
	r := &responsesReply{}
	var input json.RawMessage
	var store bool
	c.Params = map[string]any{}
	_, e1 := f.take("model", &c.Model)
	_, e2 := f.take("input", &input)
	_, e3 := f.take("instructions", &r.instructions)
	_, e4 := f.take("stream", &c.Stream)
	_, e5 := f.take("previous_response_id", &c.Thread)
	_, e6 := f.take("store", &store) // 只校验类型：Vox 不存，响应里如实回 false
	_, e7 := f.take("metadata", &r.metadata)
	noTools := "tool calling is not supported yet"
	if err := firstErr(e1, e2, e3, e4, e5, e6, e7,
		f.param("max_output_tokens", "max_tokens", c.Params),
		f.param("temperature", "temperature", c.Params),
		f.param("top_p", "top_p", c.Params),
		f.rejectUnless("tools", isEmptyArray, noTools),
		f.rejectUnless("tool_choice", isOneOf("none", "auto"), noTools),
		f.rejectUnless("text", isPlainTextFormat, "only plain text output is supported"),
		f.rejectUnless("truncation", isOneOf("disabled"), "automatic truncation is not supported"),
	); err != nil {
		return call{}, nil, err
	}
	f.drop("user", "safety_identifier", "prompt_cache_key", "service_tier", "parallel_tool_calls", "stream_options")
	if err := f.rest(); err != nil {
		return call{}, nil, err
	}
	if c.Model == "" {
		return call{}, nil, badRequest("model is required")
	}
	if r.instructions != nil {
		c.Messages = append(c.Messages, contract.TextMessage(contract.RoleSystem, *r.instructions))
	}
	msgs, err := parseResponsesInput(input)
	if err != nil {
		return call{}, nil, err
	}
	c.Messages = append(c.Messages, msgs...)
	r.params = c.Params
	return c, r, nil
}

// isPlainTextFormat 放行 text: {"format":{"type":"text"}}（以及默认的 verbosity）。
func isPlainTextFormat(b json.RawMessage) bool {
	var t struct {
		Format *struct {
			Type string `json:"type"`
		} `json:"format"`
		Verbosity string `json:"verbosity"`
	}
	return json.Unmarshal(b, &t) == nil &&
		(t.Format == nil || t.Format.Type == "text") && oneOf(t.Verbosity, "", "medium")
}

func parseResponsesInput(raw json.RawMessage) ([]contract.Message, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []contract.Message{contract.TextMessage(contract.RoleUser, s)}, nil
	}
	var items []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, badRequest("input must be a string or an array of items: %v", err)
	}
	out := make([]contract.Message, 0, len(items))
	for i, it := range items {
		if it.Type != "" && it.Type != "message" {
			return nil, badRequest("input[%d]: item type %q is not supported", i, it.Type)
		}
		role, err := normRole(it.Role, contract.RoleSystem, contract.RoleUser, contract.RoleAssistant)
		if err != nil {
			return nil, badRequest("input[%d]: %v", i, err)
		}
		// 回放上一轮的输出时，assistant 消息里是 output_text 片段，所以两种文本片段都认。
		parts, err := parseContent(it.Content, "input_text", "output_text")
		if err != nil {
			return nil, badRequest("input[%d]: %v", i, err)
		}
		out = append(out, contract.Message{Role: role, Content: parts})
	}
	return out, nil
}

type responsesReply struct {
	instructions *string
	metadata     map[string]string
	params       map[string]any

	m    meta
	seq  int
	text []byte // 流式时累积的完整文本，done 事件要用
}

func (r *responsesReply) respID() string { return "resp_" + r.m.ID }
func (r *responsesReply) msgID() string  { return "msg_" + r.m.ID }

// message 是唯一的输出项：一条 assistant 消息，一个 output_text 片段。
func (r *responsesReply) message(status, text string, withPart bool) map[string]any {
	content := []any{}
	if withPart {
		content = append(content, outputText(text))
	}
	return map[string]any{
		"type": "message", "id": r.msgID(), "status": status, "role": "assistant", "content": content,
	}
}

func outputText(text string) map[string]any {
	return map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}
}

// outcome 把结束原因换成 Response 的 status 和 incomplete_details：
// length → incomplete / max_output_tokens，content_filter → incomplete / content_filter，其余 completed。
func outcome(t contract.TurnEnd) (status string, details map[string]any) {
	switch t.Reason {
	case contract.TurnLength:
		return "incomplete", map[string]any{"reason": "max_output_tokens"}
	case contract.TurnContentFilter:
		return "incomplete", map[string]any{"reason": "content_filter"}
	default:
		return "completed", nil
	}
}

// object 是 Response 对象。output 为 nil 时是空数组（进行中）。
func (r *responsesReply) object(status string, output []any, u *contract.Usage, failure map[string]any) map[string]any {
	if output == nil {
		output = []any{}
	}
	metadata := r.metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	o := map[string]any{
		"id": r.respID(), "object": "response", "created_at": r.m.Created.Unix(),
		"status": status, "model": r.m.Model, "output": output,
		"error": failure, "incomplete_details": nil,
		"instructions": r.instructions, "metadata": metadata,
		"temperature": r.params["temperature"], "top_p": r.params["top_p"],
		"max_output_tokens": r.params["max_tokens"],
		"tools":             []any{}, "tool_choice": "none", "parallel_tool_calls": false,
		"text":       map[string]any{"format": map[string]string{"type": "text"}},
		"truncation": "disabled",
		// 照实回答：Vox 不存响应，下一轮也就不能用这个 id 续接。
		"store": false, "previous_response_id": nil,
		"usage": nil,
	}
	if u != nil {
		o["usage"] = map[string]any{
			"input_tokens":          u.InputTokens,
			"input_tokens_details":  map[string]int64{"cached_tokens": u.CacheReadTokens},
			"output_tokens":         u.OutputTokens,
			"output_tokens_details": map[string]int64{"reasoning_tokens": u.ReasoningTokens},
			"total_tokens":          u.InputTokens + u.OutputTokens,
		}
	}
	return o
}

func (r *responsesReply) unary(w http.ResponseWriter, m meta, text string, u *contract.Usage, end contract.TurnEnd) {
	r.m = m
	status, details := outcome(end)
	o := r.object(status, []any{r.message(status, text, true)}, u, nil)
	o["incomplete_details"] = details
	writeJSON(w, http.StatusOK, o)
}

// send 写一个流式事件：事件名和 data 里的 type 相同，每个事件带递增的 sequence_number。
func (r *responsesReply) send(e *events, typ string, v map[string]any) {
	v["type"] = typ
	v["sequence_number"] = r.seq
	r.seq++
	e.send(typ, v)
}

func (r *responsesReply) at(v map[string]any) map[string]any {
	v["item_id"] = r.msgID()
	v["output_index"] = 0
	v["content_index"] = 0
	return v
}

func (r *responsesReply) begin(e *events, m meta) {
	r.m = m
	r.send(e, "response.created", map[string]any{"response": r.object("in_progress", nil, nil, nil)})
	r.send(e, "response.output_item.added", map[string]any{"output_index": 0, "item": r.message("in_progress", "", false)})
	r.send(e, "response.content_part.added", r.at(map[string]any{"part": outputText("")}))
}

func (r *responsesReply) delta(e *events, text string) {
	r.text = append(r.text, text...)
	r.send(e, "response.output_text.delta", r.at(map[string]any{"delta": text, "logprobs": []any{}}))
}

// end 的最后一个事件：正常结束是 response.completed，被截断 / 被过滤是 response.incomplete。
func (r *responsesReply) end(e *events, u *contract.Usage, end contract.TurnEnd) {
	text := string(r.text)
	status, details := outcome(end)
	r.send(e, "response.output_text.done", r.at(map[string]any{"text": text, "logprobs": []any{}}))
	r.send(e, "response.content_part.done", r.at(map[string]any{"part": outputText(text)}))
	item := r.message(status, text, true)
	r.send(e, "response.output_item.done", map[string]any{"output_index": 0, "item": item})
	o := r.object(status, []any{item}, u, nil)
	o["incomplete_details"] = details
	r.send(e, "response."+status, map[string]any{"response": o})
}

func (r *responsesReply) abort(e *events, err error) {
	status, _ := classify(err)
	code := "server_error"
	if status == http.StatusTooManyRequests {
		code = "rate_limit_exceeded"
	}
	item := r.message("incomplete", string(r.text), true)
	r.send(e, "response.failed", map[string]any{
		"response": r.object("failed", []any{item}, nil, map[string]any{"code": code, "message": fmt.Sprint(err)}),
	})
}
