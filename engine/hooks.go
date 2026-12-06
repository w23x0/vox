package engine

import (
	"errors"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
)

// SessionInfo 描述一个会话，传给钩子。
type SessionInfo struct {
	Tenant  string        `json:"tenant"`
	ID      string        `json:"id"`
	Profile string        `json:"profile"`
	Driver  string        `json:"driver"`
	Mode    contract.Mode `json:"mode"`
	// Upstream 是背后的厂商模型（模型目录里的 "provider/id"，来自 Spec.Upstream）；空 = 没声明。
	Upstream string    `json:"upstream,omitempty"`
	Started  time.Time `json:"started"`

	// Caller 是发起这次调用的一方，由网关填（远端节点的机器 ID 等）；空 = 网关没说。
	Caller string `json:"caller,omitempty"`
	// Via：Profile 是路线时，实际选中的候选 profile；否则为空。Driver / Upstream 都按它填。
	Via string `json:"via,omitempty"`
	// Node 是实际调模型的机器 ID；空 = 本机。Security 是整条路线的安全等级。
	Node     string            `json:"node,omitempty"`
	Security contract.Security `json:"security"`
	// Deliver 是这次的字还推给哪些收字方（机器 ID），见 OpenOptions.Deliver。
	Deliver []string `json:"deliver,omitempty"`
	// Legs 是选中这条路时估的整段延迟（带收字方时才有，数据不全时为空）。
	Legs *Legs `json:"legs,omitempty"`
}

// Stats 是会话结束时的统计。
type Stats struct {
	Duration    time.Duration
	FirstOutput time.Duration // 首帧延迟；没有输出时为 0
	FramesIn    uint64
	FramesOut   uint64
	InDropped   uint64 // 输入侧 Realtime 队列丢弃的音频帧

	// Usage 是这次调用的累计用量（driver 各次 Report 之和），出错、被取消时是截至结束已上报的部分。
	Usage contract.Usage
	// UsageReported：driver 是否上报过用量。false 时 Usage 全零，但不代表上游没收费
	// （比如流式输出到一半被取消，上游的用量还没发回来）。
	UsageReported bool
	// Cost 是按模型目录算出的费用。
	Cost Cost
}

// Cost 是一次调用的费用。Err 非 nil 时 Amount 无意义（是 0，但不是「免费」）。
type Cost struct {
	Amount   float64 // 金额，币种见 Currency
	Currency string  // "USD" | "CNY"；没找到价格时为空
	// Price 是计价用的价格表（与目录共享，不要修改）；没找到时为 nil。
	// Price.Unverified 为 true 时金额来自没核实过的价格，记账前请自行判断。
	Price *catalog.Price
	// Err 说明为什么算不出：
	//   errors.Is(err, catalog.ErrNotPriced)  没有上游模型、目录里没有、没有价格、或有用量的计价项没定价
	//   errors.Is(err, ErrNoUsage)            driver 没上报任何用量
	Err error
}

// ErrNoUsage：调用结束时 driver 一次用量也没报。可能上游根本没被调到（握手失败、调用方提前取消），
// 也可能上游已经计费但用量没来得及回来——两者内核分不清，所以不记 0。
var ErrNoUsage = errors.New("engine: driver reported no usage")

// Hooks 是用量与延迟的观测点（计费、配额、指标都从这里接）。
// 钩子在会话的关键路径上同步调用，实现必须快且不阻塞；需要重活就自己丢进 channel 异步处理。
//
// 一个会话就是一次 Call（一次 Model.Run）。记账接 SessionEnd：每个会话不管正常结束、出错、
// 被取消还是没启动就被回收，都恰好调用一次，Stats 里带着累计用量和算好的费用。
// Usage 是 driver 每次上报的增量，适合做实时配额（比如长连接的实时翻译边用边扣）。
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
