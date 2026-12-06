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
package echo

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/w23x0/Vox/contract"
)

func init() { contract.Register("echo", Driver{}) }

// Driver 的配置见包注释。
type Driver struct{}

type config struct {
	Audio    *contract.AudioFormat `json:"audio,omitempty"`
	Upstream string                `json:"upstream,omitempty"`
	Usage    *contract.Usage       `json:"usage,omitempty"`
}

func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("echo: config: %w", err)
		}
	}
	m := model{usage: c.Usage}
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
}

// Run 支持全部三种形态：它只是逐帧回送，直到输入关闭或 ctx 取消。
func (m model) Run(ctx context.Context, c contract.Call) error {
	if m.usage != nil {
		defer c.Report(*m.usage)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				return nil
			}
			if err := c.Out.Put(ctx, f); err != nil {
				return err
			}
		}
	}
}

// described 是声明了能力（音频格式或上游模型）的 echo。分成两个类型，是为了让无配置的 echo 保持"能力未声明"。
type described struct {
	model
	spec contract.Spec
}

func (d described) Spec() contract.Spec { return d.spec }
