// Package echo 是回环 driver：输入什么原样输出什么（包括控制帧），
// 只用于手工冒烟验证"网关 → 引擎 → driver → hub → 网关"整条链路。
//
// 配置可选：{"audio":{"codec":"pcm16","rate":16000,"channels":1}} 让它声明 Spec，
// 假装成一个要 16 kHz 输入、出 16 kHz 音频的模型——用来验证网关的转码与重采样。
// 不给配置时不声明能力（和以前一样）。
//
// 验证计费链路用的两个可选项（不模拟任何厂商，用量是配置里写死的数，不是测出来的）：
//
//	{"upstream":"alibaba-cn/qwen-flash"}   在 Spec 里声明背后的模型，内核据此查价
//	{"usage":{"input_tokens":10,…}}         每次调用结束时（含出错、被取消）原样上报这份用量
//
// 验证选路用：{"delay_ms":300} 让每次调用的第一帧输出晚这么久才发（假装是一条慢路）。
//
// 轮次结束（contract.CtlTurnEnd）：
//
//   - Unary / ServerStream：输入里的文本（纯文本帧、消息帧里的文字）按顺序回成纯文本增量——这样兼容接口
//     （/v1/chat/completions 等）真能拿到「回答」；输入关闭后发一个 turn_end。调用参数里给了
//     {"max_tokens":N} 时，回送的文本截到 N 个字符（echo 没有分词器，一个字符算一个 token），
//     turn_end 的原因是 length，否则是 stop。
//   - Duplex：逐帧原样回送；每回送完一个纯文本帧（契约里一个纯文本帧 = 用户说的一句话）发一个 stop，
//     回送 CtlInterrupt 之后发一个 interrupted。音频没有断句信息，不发——网关对音频退回自己的兜底判断。
package echo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
)

func init() { contract.Register("echo", Driver{}) }

// Driver 的配置见包注释。
type Driver struct{}

type config struct {
	Audio    *contract.AudioFormat `json:"audio,omitempty"`
	Upstream string                `json:"upstream,omitempty"`
	Usage    *contract.Usage       `json:"usage,omitempty"`
	DelayMS  int                   `json:"delay_ms,omitempty"`
}

func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("echo: config: %w", err)
		}
	}
	if c.DelayMS < 0 {
		return nil, fmt.Errorf("echo: delay_ms must be >= 0")
	}
	m := model{usage: c.Usage, delay: time.Duration(c.DelayMS) * time.Millisecond}
	if c.Audio == nil && c.Upstream == "" {
		return m, nil
	}
	spec := contract.Spec{
		Modes:    []contract.Mode{contract.Unary, contract.ServerStream, contract.Duplex},
		Upstream: c.Upstream,
	}
	if c.Audio != nil {
		a := *c.Audio
		spec.AudioIn, spec.AudioOut = &a, &a
	}
	return described{model: m, spec: spec}, nil
}

type model struct {
	usage *contract.Usage // 非 nil 时每次调用结束上报一次
	delay time.Duration   // 第一帧输出前的延迟
}

// Run 支持全部三种形态：逐帧回送，直到输入关闭或 ctx 取消。轮次结束信号见包注释。
func (m model) Run(ctx context.Context, c contract.Call) error {
	if m.usage != nil {
		defer c.Report(*m.usage)
	}
	var p struct {
		MaxTokens *int `json:"max_tokens"`
	}
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("%w: echo: params: %v", contract.ErrBadInput, err)
		}
	}
	left, truncated := -1, false // 还能回送的字符数；-1 = 不限
	if p.MaxTokens != nil {
		left = max(*p.MaxTokens, 0)
	}
	delay := m.delay
	put := func(f contract.Frame) error {
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			delay = 0
		}
		return c.Out.Put(ctx, f)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				if c.Mode == contract.Duplex {
					return nil
				}
				reason := contract.TurnStop
				if truncated {
					reason = contract.TurnLength
				}
				return put(contract.EndTurn(reason))
			}
			if c.Mode == contract.Duplex {
				if err := put(f); err != nil {
					return err
				}
				switch {
				case f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == ""):
					if err := put(contract.EndTurn(contract.TurnStop)); err != nil {
						return err
					}
				case f.IsControl(contract.CtlInterrupt):
					if err := put(contract.EndTurn(contract.TurnInterrupted)); err != nil {
						return err
					}
				}
				continue
			}
			if f.Kind != contract.KindText {
				if err := put(f); err != nil {
					return err
				}
				continue
			}
			text := textOf(f)
			if left >= 0 {
				if r := []rune(text); len(r) > left {
					text, truncated = string(r[:left]), true
				}
				left -= len([]rune(text))
			}
			if text != "" {
				if err := put(contract.Text(text)); err != nil {
					return err
				}
			}
		}
	}
}

// textOf 取出文本帧里的文字：纯文本帧原样，消息帧取各文本片段拼起来，字幕帧取快照全文。
func textOf(f contract.Frame) string {
	switch f.Codec {
	case contract.CodecMessage:
		var m contract.Message
		if json.Unmarshal(f.Data, &m) != nil {
			return ""
		}
		var b strings.Builder
		for _, p := range m.Content {
			b.WriteString(p.Text)
		}
		return b.String()
	case contract.CodecCaption:
		var cap contract.Caption
		_ = json.Unmarshal(f.Data, &cap)
		return cap.Text
	default:
		return string(f.Data)
	}
}

// described 是声明了能力（音频格式或上游模型）的 echo。分成两个类型，是为了让无配置的 echo 保持"能力未声明"。
type described struct {
	model
	spec contract.Spec
}

func (d described) Spec() contract.Spec { return d.spec }
