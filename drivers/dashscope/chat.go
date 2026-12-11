package dashscope

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/w23x0/Vox/contract"
)

// chatModel 走 OpenAI 兼容接口（/compatible-mode/v1/chat/completions），支持文本 Unary 与 SSE 流式。
//
// 输入：CodecMessage 帧按顺序变成 messages（完整对话历史，system 提示也是一条消息）；
// 纯文本帧拼成一条 user 消息，保持"问一句"的老用法。
// 调用参数 Params（可选）原样合并进请求体（如 temperature、max_tokens）。
type chatModel struct {
	cfg  config
	key  string
	http *http.Client
}

func (m *chatModel) Spec() contract.Spec {
	return contract.Spec{
		Modes:       []contract.Mode{contract.Unary, contract.ServerStream},
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindText},
		Output:      []contract.Kind{contract.KindText},
		Upstream:    m.cfg.upstream(),
	}
}

func (m *chatModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode == contract.Duplex {
		return contract.ErrUnsupported
	}
	msgs, err := collectMessages(ctx, c.In)
	if err != nil {
		return err
	}
	body, err := m.buildBody(msgs, c.Params, c.Mode == contract.ServerStream)
	if err != nil {
		return err
	}

	// 请求体已经读完攒好，地域没确定时可以原样换一个地域重发（见 region.go）。
	var resp *http.Response
	err = m.cfg.reg.try(func(endpoint string) error {
		// NewRequestWithContext 是级联取消的落点：ctx 一取消，底层 TCP 连接上的请求就被中止。
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/compatible-mode/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+m.key)
		req.Header.Set("Content-Type", "application/json")
		r, err := m.http.Do(req)
		if err != nil {
			return fmt.Errorf("dashscope: %w", err)
		}
		if r.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 2048))
			r.Body.Close()
			return fmt.Errorf("dashscope: %w", httpError(r.StatusCode, body))
		}
		resp = r
		return nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if c.Mode == contract.ServerStream {
		return readSSE(ctx, resp.Body, c)
	}
	return readUnary(ctx, resp.Body, c)
}

// chatMessage 是上游 messages 数组的一项。content 用字符串而不是片段数组：
// 百炼兼容接口的所有文本模型都认字符串，片段数组只有部分（多模态）模型认。
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// collectMessages 读完所有输入帧（输入关闭为止），按顺序转成上游 messages。
//
// 连续的纯文本帧拼成一条 user 消息；遇到 message 帧时先把攒着的文本收成一条，
// 这样两种帧混着送也保持先后顺序。
func collectMessages(ctx context.Context, in <-chan contract.Frame) ([]chatMessage, error) {
	var msgs []chatMessage
	var pending strings.Builder
	flush := func() {
		if pending.Len() > 0 {
			msgs = append(msgs, chatMessage{Role: contract.RoleUser, Content: pending.String()})
			pending.Reset()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case f, ok := <-in:
			if !ok {
				flush()
				if len(msgs) == 0 {
					return nil, fmt.Errorf("%w: dashscope: empty input", contract.ErrBadInput)
				}
				return msgs, nil
			}
			if f.Kind != contract.KindText {
				continue
			}
			switch f.Codec {
			case contract.CodecMessage:
				flush()
				m, err := toChatMessage(f.Data)
				if err != nil {
					return nil, err
				}
				msgs = append(msgs, m)
			case contract.CodecText, "":
				pending.Write(f.Data)
			}
		}
	}
}

// toChatMessage 解析一条 message 帧。只认文本片段：其余类型直接报错，
// 悄悄丢掉图片或工具结果会让模型在缺内容的情况下照样作答，比报错更难排查。
func toChatMessage(data []byte) (chatMessage, error) {
	var m contract.Message
	if err := json.Unmarshal(data, &m); err != nil {
		return chatMessage{}, fmt.Errorf("%w: dashscope: bad message frame: %v", contract.ErrBadInput, err)
	}
	switch m.Role {
	case contract.RoleSystem, contract.RoleUser, contract.RoleAssistant:
	case contract.RoleTool:
		// 上游的 tool 消息必须带 tool_call_id，要等 tool_call / tool_result 片段落地才有得填。
		return chatMessage{}, fmt.Errorf("%w: dashscope: role %q not supported yet", contract.ErrBadInput, m.Role)
	default:
		return chatMessage{}, fmt.Errorf("%w: dashscope: unknown role %q", contract.ErrBadInput, m.Role)
	}
	var sb strings.Builder
	for _, p := range m.Content {
		if p.Type != contract.PartText {
			return chatMessage{}, fmt.Errorf("%w: dashscope: content part type %q not supported", contract.ErrBadInput, p.Type)
		}
		sb.WriteString(p.Text)
	}
	return chatMessage{Role: m.Role, Content: sb.String()}, nil
}

func (m *chatModel) buildBody(msgs []chatMessage, params json.RawMessage, stream bool) ([]byte, error) {
	extra := map[string]any{}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &extra); err != nil {
			return nil, fmt.Errorf("%w: dashscope: params must be a JSON object: %v", contract.ErrBadInput, err)
		}
	}
	body := extra // 透传参数作底，固定字段覆盖其上
	body["model"] = m.cfg.Model
	body["messages"] = msgs
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]bool{"include_usage": true}
	} else {
		delete(body, "stream") // 透传里的 stream:true 会让上游回 SSE，而这里按单个 JSON 解析
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

// usage 是兼容接口返回的 usage 对象。
//
// 字段对照官方 SDK（dashscope-sdk-python v2.1.5）dashscope/protocols/openai.py 的 _translate_usage
// 与 tests/test_protocols.py：prompt_tokens / completion_tokens 是总数，
// prompt_tokens_details.cached_tokens（命中缓存，含在 prompt_tokens 里）、
// completion_tokens_details.reasoning_tokens（思考，含在 completion_tokens 里）是细分。
// 本 driver 只发文本，音频/图片 token 不会出现，所以不解析。
type usage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *usage) toContract() contract.Usage {
	cu := contract.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
	if d := u.PromptTokensDetails; d != nil {
		cu.CacheReadTokens = d.CachedTokens
	}
	if d := u.CompletionTokensDetails; d != nil {
		cu.ReasoningTokens = d.ReasoningTokens
	}
	return cu
}

func (u *usage) report(c contract.Call) {
	if u != nil {
		c.Report(u.toContract())
	}
}

func readUnary(ctx context.Context, r io.Reader, c contract.Call) error {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *usage          `json:"usage"`
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("dashscope: read: %w", err)
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("dashscope: decode: %w", err)
	}
	if len(resp.Choices) == 0 {
		if code, msg, ok := errorBody(body); ok && (resp.Error != nil || resp.Code != "") {
			return fmt.Errorf("dashscope: %w", classify(0, code, msg)) // HTTP 200 里装着错误
		}
		return errors.New("dashscope: no choices in response")
	}
	resp.Usage.report(c)
	ch := resp.Choices[0]
	if err := c.Out.Put(ctx, contract.Text(ch.Message.Content)); err != nil {
		return err
	}
	return c.Out.Put(ctx, finishReason(ch.FinishReason).Frame())
}

// readSSE 逐行解析 "data: {...}"，每个非空 delta 变成一个文本帧，直到 [DONE]。
//
// finish_reason 在最后一个带内容的块里，usage 在其后 choices 为空的块里（stream_options.include_usage），
// 所以 turn_end 等到 [DONE] 才发。
//
// 流里也可能来错误块（SDK 的 _sse_error_body 认 {"error":{…}} 和顶层 {"code",…} 两种）。
// 已经吐过字之后被内容审核拦下，按 OpenAI 的惯例算「这一轮被过滤、到此为止」（content_filter），
// 而不是把已经给出的内容作废；其余错误照常返回。
func readSSE(ctx context.Context, r io.Reader, c contract.Call) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var finish string
	started := false
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue // 空行、注释、event: 行
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return c.Out.Put(ctx, finishReason(finish).Frame())
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *usage          `json:"usage"`
			Error json.RawMessage `json:"error"`
			Code  string          `json:"code"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("dashscope: bad SSE chunk: %w", err)
		}
		if (chunk.Error != nil && string(chunk.Error) != "null") || chunk.Code != "" {
			code, msg, _ := errorBody([]byte(data))
			ue := classify(0, code, msg)
			if started && ue.Class == contract.UpstreamContentFilter {
				return c.Out.Put(ctx, contract.TurnEnd{Reason: contract.TurnContentFilter, Code: code, Message: msg}.Frame())
			}
			return fmt.Errorf("dashscope: %w", ue)
		}
		chunk.Usage.report(c)
		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finish = *ch.FinishReason
			}
			if ch.Delta.Content == "" {
				continue
			}
			started = true
			if err := c.Out.Put(ctx, contract.Text(ch.Delta.Content)); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("dashscope: read stream: %w", err)
	}
	return errors.New("dashscope: stream ended without [DONE]")
}
