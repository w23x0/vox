package openai

// Chat Completions（POST /v1/chat/completions），文本 Unary 与 SSE 流式。**仅对照文档 / SDK，未真测。**
//
// 和 dashscope 的兼容接口 driver 是同一种协议，写法也一样（以后可以抽成共用包）：
// message 帧按顺序变成 messages，纯文本帧拼成一条 user 消息；Params 原样合并进请求体（temperature 等）。
// usage 字段对照 openai-python 3.65.0 types/completion_usage.py：prompt_tokens / completion_tokens 是总数，
// prompt_tokens_details.cached_tokens、completion_tokens_details.reasoning_tokens 是其中的细分。
// 本 driver 只发文本，音频 token 细分不会出现，不解析。
//
// 结束：最后一帧输出之后发 contract.CtlTurnEnd，原因按 finish_reason（stop / length / content_filter，见 errors.go 的
// finishReason）；流式要等到 [DONE] 才发（finish_reason 在最后一个带内容的块里，usage 在其后的块里）。
// 错误：非 200 按错误体和状态码归成 contract.UpstreamError；流里来了错误块（openai-python _streaming.py：
// data 里带 error 就抛 APIError）同样归类返回。OpenAI 的内容审核走 finish_reason = content_filter，不走错误块，
// 所以不需要 dashscope 那种「已出字后被拦按 content_filter 收尾」的特判。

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

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.Endpoint+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = authHeader(m.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.http.Do(req)
	if err != nil {
		return fmt.Errorf("openai: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return httpError(resp.StatusCode, body) // 归类见 errors.go
	}
	if c.Mode == contract.ServerStream {
		return readSSE(ctx, resp.Body, c)
	}
	return readUnary(ctx, resp.Body, c)
}

// collectMessages 读完输入，按顺序转成 messages。连续的纯文本帧拼成一条 user 消息。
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
					return nil, fmt.Errorf("%w: openai: empty input", contract.ErrBadInput)
				}
				return msgs, nil
			}
			if f.Kind != contract.KindText {
				continue
			}
			switch f.Codec {
			case contract.CodecMessage:
				flush()
				msg, text, err := decodeMessage(f.Data)
				if err != nil {
					return nil, err
				}
				msgs = append(msgs, chatMessage{Role: msg.Role, Content: text})
			case contract.CodecText, "":
				pending.Write(f.Data)
			}
		}
	}
}

func (m *chatModel) buildBody(msgs []chatMessage, params json.RawMessage, stream bool) ([]byte, error) {
	body := map[string]any{}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &body); err != nil {
			return nil, fmt.Errorf("%w: openai: params must be a JSON object: %v", contract.ErrBadInput, err)
		}
	}
	body["model"] = m.cfg.Model
	body["messages"] = msgs
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]bool{"include_usage": true}
	} else {
		delete(body, "stream")
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

type chatUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *chatUsage) report(c contract.Call) {
	if u == nil {
		return
	}
	cu := contract.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
	if d := u.PromptTokensDetails; d != nil {
		cu.CacheReadTokens = d.CachedTokens
	}
	if d := u.CompletionTokensDetails; d != nil {
		cu.ReasoningTokens = d.ReasoningTokens
	}
	c.Report(cu)
}

func readUnary(ctx context.Context, r io.Reader, c contract.Call) error {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *chatUsage `json:"usage"`
	}
	if err := json.NewDecoder(r).Decode(&resp); err != nil {
		return fmt.Errorf("openai: decode: %w", err)
	}
	resp.Usage.report(c)
	if len(resp.Choices) == 0 {
		return errors.New("openai: no choices in response")
	}
	ch := resp.Choices[0]
	if err := c.Out.Put(ctx, contract.Text(ch.Message.Content)); err != nil {
		return err
	}
	return c.Out.Put(ctx, finishReason(ch.FinishReason).Frame())
}

func readSSE(ctx context.Context, r io.Reader, c contract.Call) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var finish string
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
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
			Usage *chatUsage      `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("openai: bad SSE chunk: %w", err)
		}
		if e := string(chunk.Error); e != "" && e != "null" && e != "{}" && e != `""` && e != "false" {
			a, _ := errorBody([]byte(data))
			return fmt.Errorf("openai: %w", a.classify(0))
		}
		chunk.Usage.report(c)
		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finish = *ch.FinishReason
			}
			if ch.Delta.Content == "" {
				continue
			}
			if err := c.Out.Put(ctx, contract.Text(ch.Delta.Content)); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("openai: read stream: %w", err)
	}
	return errors.New("openai: stream ended without [DONE]")
}
