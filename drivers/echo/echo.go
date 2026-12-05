// Package echo 是回环 driver：输入什么原样输出什么（包括控制帧），
// 只用于手工冒烟验证"网关 → 引擎 → driver → hub → 网关"整条链路。
package echo

import (
	"context"
	"encoding/json"

	"github.com/w23x0/Vox/contract"
)

func init() { contract.Register("echo", Driver{}) }

// Driver 没有配置。
type Driver struct{}

func (Driver) Open(json.RawMessage) (contract.Model, error) { return model{}, nil }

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
