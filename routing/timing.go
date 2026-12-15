package routing

import (
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
)

type Basis string

const (
	Measured  Basis = "measured"
	Estimated Basis = "estimated"
)

// Delay 的零值表示未知。已知为零的本机耗时用 Measured 或 Estimated 显式标明。
type Delay struct {
	Duration time.Duration
	Basis    Basis
}

func (d Delay) Known() bool { return d.Basis == Measured || d.Basis == Estimated }

// Valid 允许未知、非负实测和非负估算。
func (d Delay) Valid() bool { return d == (Delay{}) || (d.Known() && d.Duration >= 0) }
func (d Delay) String() string {
	if !d.Known() {
		return "未知"
	}
	label := "估算"
	if d.Basis == Measured {
		label = "实测"
	}
	return label + d.Duration.Round(time.Microsecond).String()
}

type Timing struct {
	First Delay
	Final Delay
}

// Valid 排除负耗时和定稿早于首条的记录。
func (t Timing) Valid() bool {
	return t.First.Valid() && t.Final.Valid() && (!t.First.Known() || !t.Final.Known() || t.First.Duration <= t.Final.Duration)
}

func (t Timing) plus(h Delay) Timing {
	return t.add(Timing{First: h, Final: h})
}

func (t Timing) add(next Timing) Timing {
	add := func(d, h Delay) Delay {
		if !h.Known() || !d.Known() {
			return Delay{}
		}
		// 分段样本相加仍是对整条路径的估算，不能冒充同一发言的端到端实测。
		return Delay{Duration: d.Duration + h.Duration, Basis: Estimated}
	}
	return Timing{First: add(t.First, next.First), Final: add(t.Final, next.Final)}
}

func earlier(a, b Timing) bool {
	for _, p := range [][2]Delay{{a.First, b.First}, {a.Final, b.Final}} {
		x, y := p[0], p[1]
		if x.Known() != y.Known() {
			return x.Known()
		}
		if x.Duration != y.Duration {
			return x.Duration < y.Duration
		}
	}
	return false
}

// Observe 记录同一句译文的首次可读快照和定稿。elapsed 必须从同一原声起点、用同一个
// 时钟计时。只有接收时刻、没有产生时刻时，应保留未知或合并已知的分段估计。
// 每个会话、来源、语句 ID 各用一份 Timing；切换显示位置不会重新开始计时。
func (t *Timing) Observe(c contract.Caption, elapsed time.Duration) {
	if elapsed < 0 || c.ID == "" || c.Role != contract.CaptionTarget || strings.TrimSpace(c.Text) == "" || t.Final.Known() {
		return
	}
	at := Delay{Duration: elapsed, Basis: Measured}
	if !t.First.Known() {
		t.First = at
	}
	if c.Final && elapsed >= t.First.Duration {
		t.Final = at
	}
}
