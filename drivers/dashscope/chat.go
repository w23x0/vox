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
// 调用参数 Params（可选）：{"system": "…"} 变成 system 消息，其余键原样合并进请求体
// （如 temperature、max_tokens）。
type chatModel struct {
	cfg  config
	key  string
	http *http.Client
}

func (m *chatModel) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.ServerStream}}
}

func (m *chatModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode == contract.Duplex {
		return contract.ErrUnsupported
	}
	prompt, err := collectText(ctx, c.In)
	if err != nil {
		return err
	}
	body, err := m.buildBody(prompt, c.Params, c.Mode == contract.ServerStream)
	if err != nil {
		return err
	}

	// NewRequestWithContext 是级联取消的落点：ctx 一取消，底层 TCP 连接上的请求就被中止。
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.Endpoint+"/compatible-mode/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.http.Do(req)
	if err != nil {
		return fmt.Errorf("dashscope: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("dashscope: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
	}
	if c.Mode == contract.ServerStream {
		return readSSE(ctx, resp.Body, c)
	}
	return readUnary(ctx, resp.Body, c)
}

// collectText 读完所有输入文本帧（输入关闭为止），拼成一条 user 消息。
func collectText(ctx context.Context, in <-chan contract.Frame) (string, error) {
	var sb strings.Builder
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case f, ok := <-in:
			if !ok {
				if sb.Len() == 0 {
					return "", errors.New("dashscope: empty input")
				}
				return sb.String(), nil
			}
			if f.Kind == contract.KindText {
				sb.Write(f.Data)
			}
		}
	}
}

func (m *chatModel) buildBody(prompt string, params json.RawMessage, stream bool) ([]byte, error) {
	extra := map[string]any{}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &extra); err != nil {
			return nil, fmt.Errorf("dashscope: params must be a JSON object: %w", err)
		}
	}
	var msgs []map[string]string
	if sys, ok := extra["system"].(string); ok {
		msgs = append(msgs, map[string]string{"role": "system", "content": sys})
		delete(extra, "system")
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": prompt})

	body := extra // 透传参数作底，固定字段覆盖其上
	body["model"] = m.cfg.Model
	body["messages"] = msgs
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]bool{"include_usage": true}
	}
	return json.Marshal(body)
}

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func (u *usage) report(c contract.Call) {
	if u != nil {
		c.Report(contract.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens})
	}
}

func readUnary(ctx context.Context, r io.Reader, c contract.Call) error {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *usage `json:"usage"`
	}
	if err := json.NewDecoder(r).Decode(&resp); err != nil {
		return fmt.Errorf("dashscope: decode: %w", err)
	}
	if len(resp.Choices) == 0 {
		return errors.New("dashscope: no choices in response")
	}
	resp.Usage.report(c)
	return c.Out.Put(ctx, contract.Text(resp.Choices[0].Message.Content))
}

// readSSE 逐行解析 "data: {...}"，每个非空 delta 变成一个文本帧，直到 [DONE]。
func readSSE(ctx context.Context, r io.Reader, c contract.Call) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue // 空行、注释、event: 行
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("dashscope: bad SSE chunk: %w", err)
		}
		chunk.Usage.report(c)
		for _, ch := range chunk.Choices {
			if ch.Delta.Content == "" {
				continue
			}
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
