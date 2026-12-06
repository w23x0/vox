// Package echo 是回环 driver：输入什么原样输出什么（包括控制帧），
// 只用于手工冒烟验证"网关 → 引擎 → driver → hub → 网关"整条链路。
//
// 配置可选：{"audio":{"codec":"pcm16","rate":16000,"channels":1}} 让它声明 Spec，
// 假装成一个要 16 kHz 输入、出 16 kHz 音频的模型——用来验证网关的转码与重采样。
// 不给配置时不声明能力（和以前一样）。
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
	Audio *contract.AudioFormat `json:"audio,omitempty"`
}

func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("echo: config: %w", err)
		}
	}
	if c.Audio == nil {
		return model{}, nil
	}
	a := *c.Audio
	return described{spec: contract.Spec{
		Modes:   []contract.Mode{contract.Unary, contract.ServerStream, contract.Duplex},
		AudioIn: &a, AudioOut: &a,
	}}, nil
}

type model struct{}

// Run 支持全部三种形态：它只是逐帧回送，直到输入关闭或 ctx 取消。
func (model) Run(ctx context.Context, c contract.Call) error {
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

// described 是声明了音频格式的 echo。分成两个类型，是为了让无配置的 echo 保持"能力未声明"。
type described struct {
	model
	spec contract.Spec
}

func (d described) Spec() contract.Spec { return d.spec }
