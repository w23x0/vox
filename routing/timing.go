package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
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

// UnmarshalJSON 用指针区分显式零和缺失或为 null 的 Duration。
// 自定义解码时，外层的 DisallowUnknownFields 不会传入这里。
func (d *Delay) UnmarshalJSON(data []byte) error {
	var v struct {
		Duration *time.Duration
		Basis    Basis
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	delay := Delay{Basis: v.Basis}
	if v.Duration != nil {
		delay.Duration = *v.Duration
	} else if v.Basis != "" {
		return errors.New("声明计时依据时必须提供非空的 Duration")
	}
	*d = delay
	return nil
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
	return t.Add(Timing{First: h, Final: h})
}

// Add 合并前后两段时间。任一段缺少的项目保持未知，分段合计标为估算。
// 如同路径评估，调用方应使用 Valid 检查输入和合计是否有效。
func (t Timing) Add(next Timing) Timing {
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
	if elapsed < 0 || strings.TrimSpace(c.ID) == "" || c.Role != contract.CaptionTarget || strings.TrimSpace(c.Text) == "" || t.Final.Known() {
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

// CaptionTiming 跟踪一次调用里第一句可读译文。零值可用，预览和定稿用同一起点。
// 语句编号只留在本次调用内，对外只取 Timing。
type CaptionTiming struct {
	id      string
	elapsed Timing
}

// Observe 只在取得首条可读译文或同一句的定稿时返回 true。
func (t *CaptionTiming) Observe(c contract.Caption, elapsed time.Duration) bool {
	if t.elapsed.Final.Known() || t.id != "" && (c.ID != t.id || !c.Final) {
		return false
	}
	before := t.elapsed
	t.elapsed.Observe(c, elapsed)
	if t.elapsed == before {
		return false
	}
	if t.elapsed.Final.Known() {
		t.id = ""
	} else {
		t.id = c.ID
	}
	return true
}

func (t CaptionTiming) Timing() Timing { return t.elapsed }

// withSample 分别采用接收方的首条和定稿时间。只有一项时保留另一项的
// 分段估算，若两者时序矛盾则只使用样本。
func (t Timing) withSample(sample Timing) Timing {
	if sample.First.Known() {
		t.First = sample.First
	}
	if sample.Final.Known() {
		t.Final = sample.Final
	}
	if !t.Valid() {
		return sample
	}
	return t
}

// knownFirst 仅在总耗时未知时用于比较同一份输入的候选。完整保留缺少
// 计时的步骤，只有相同的未知项才能抵消。部分和不作为端到端时间返回。
func (p Path) knownFirst() (time.Duration, []Step, bool) {
	var total time.Duration
	var missing []Step
	for _, step := range p.Steps {
		var delay Delay
		switch s := step.(type) {
		case Hop:
			delay = s.Delay
		case Model:
			delay = s.Elapsed.First
		}
		if !delay.Known() {
			missing = append(missing, step)
			continue
		}
		total += delay.Duration
		if total < 0 {
			return 0, nil, false
		}
	}
	return total, missing, true
}

// 没有任何完整计时可用时，以首条获准路径为基准。不同来源、不同的
// 未计时转换或通道之间没有可比性，仍按声明顺序选择。
func (d *Decision) compareSegments() bool {
	base := d.Paths[d.Index].Path
	best, missing, ok := base.knownFirst()
	if !ok {
		return false
	}
	compared := false
	for i := d.Index + 1; i < len(d.Paths); i++ {
		a := d.Paths[i]
		if a.Excluded != "" || a.Input != base.Input {
			continue
		}
		cost, unknown, ok := a.Path.knownFirst()
		if !ok || !slices.Equal(missing, unknown) || cost == best {
			continue
		}
		compared = true
		if cost < best {
			d.Index = i
			best = cost
		}
	}
	return compared
}
