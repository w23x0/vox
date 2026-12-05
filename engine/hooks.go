package engine

import (
	"time"

	"github.com/w23x0/Vox/contract"
)

// SessionInfo 描述一个会话，传给钩子。
type SessionInfo struct {
	Tenant  string        `json:"tenant"`
	ID      string        `json:"id"`
	Profile string        `json:"profile"`
	Driver  string        `json:"driver"`
	Mode    contract.Mode `json:"mode"`
	Started time.Time     `json:"started"`
}

// Stats 是会话结束时的统计。
type Stats struct {
	Duration    time.Duration
	FirstOutput time.Duration // 首帧延迟；没有输出时为 0
	FramesIn    uint64
	FramesOut   uint64
	InDropped   uint64 // 输入侧 Realtime 队列丢弃的音频帧
}

// Hooks 是用量与延迟的观测点（计费、配额、指标都从这里接）。
// 钩子在会话的关键路径上同步调用，实现必须快且不阻塞；需要重活就自己丢进 channel 异步处理。
type Hooks interface {
	SessionStart(SessionInfo)
	FirstOutput(SessionInfo, time.Duration)
	Usage(SessionInfo, contract.Usage)
	SessionEnd(SessionInfo, Stats, error)
}

// NopHooks 什么都不做。实现 Hooks 时嵌入它，就只需要重写关心的方法——
// 这是 Go 用"结构体嵌入"代替继承的典型用法。
type NopHooks struct{}

func (NopHooks) SessionStart(SessionInfo)               {}
func (NopHooks) FirstOutput(SessionInfo, time.Duration) {}
func (NopHooks) Usage(SessionInfo, contract.Usage)      {}
func (NopHooks) SessionEnd(SessionInfo, Stats, error)   {}
