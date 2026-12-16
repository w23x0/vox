package routing

import "slices"

// LocalCandidates 描述同一份输入到同一目标格式的已授权路径。各条路径
// 只公开别名和耗时。没有选项时只能交付输入，有选项时只能交付转换结果。
type LocalCandidates struct {
	Input   string        `json:"input"`
	Info    Info          `json:"info"`
	Elapsed Timing        `json:"elapsed"`
	Options []LocalOption `json:"options,omitempty"`
}

// LocalOption 是一条完整的本机处理路径。Elapsed 不含输入已有的耗时。
type LocalOption struct {
	ID      string `json:"id"`
	Elapsed Timing `json:"elapsed"`
}

// Allows 用于确认原先共享的路径仍在本次授权内。
func (c LocalCandidates) Allows(id string) bool {
	if id == "" {
		return false
	}
	if len(c.Options) == 0 {
		return id == c.Input
	}
	return slices.ContainsFunc(c.Options, func(o LocalOption) bool { return id == o.ID })
}
