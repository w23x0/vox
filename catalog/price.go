package catalog

import (
	"errors"
	"fmt"
	"sort"

	"github.com/w23x0/Vox/contract"
)

// Meter 是一个计价项。单价的计量单位由 Meter 决定（见 Unit）：
//
//	token 类   每 100 万 token
//	字符类     每 100 万字符（阿里云常写「每万字符」，×100 即可）
//	秒类       每秒
//	image      每张输出图片
//	request    每次请求
//
// 实时语音类模型常按秒或按字符计价，contract.Usage 里只有 token 数表达不了，
// 所以 Price.Cost 收的是 Quantity（任意计价项的用量），CostUsage 只是 token 场景的便捷包装。
type Meter string

const (
	Input      Meter = "input"       // 输入 token（没单列音频/图片时，含全部输入 token）
	Output     Meter = "output"      // 输出 token
	CacheRead  Meter = "cache_read"  // 命中缓存的输入 token
	CacheWrite Meter = "cache_write" // 写入缓存的输入 token
	Reasoning  Meter = "reasoning"   // 思考 token（单独计价时）

	InputAudio  Meter = "input_audio"  // 输入音频 token
	OutputAudio Meter = "output_audio" // 输出音频 token
	InputImage  Meter = "input_image"  // 输入图片 token

	InputAudioSecond  Meter = "input_audio_second"  // 输入音频时长（秒），实时 ASR/翻译常用
	OutputAudioSecond Meter = "output_audio_second" // 输出音频时长（秒）
	InputVideoSecond  Meter = "input_video_second"
	OutputVideoSecond Meter = "output_video_second" // 生成视频的时长（秒）
	SessionSecond     Meter = "session_second"      // 会话时长（秒），连接期间静音、空闲也计入

	InputChar  Meter = "input_char"  // 输入字符，TTS 常用
	OutputChar Meter = "output_char" // 输出字符

	PerImage   Meter = "image"   // 每张输出图片
	PerRequest Meter = "request" // 每次请求
)

// Scale 是该计价项单价所对应的用量（token 和字符都是 100 万，其余是 1）。
func (m Meter) Scale() float64 {
	switch m {
	case Input, Output, CacheRead, CacheWrite, Reasoning, InputAudio, OutputAudio, InputImage,
		InputChar, OutputChar:
		return 1e6
	}
	return 1
}

// Unit 是单价的计量单位，给界面显示用。
func (m Meter) Unit() string {
	switch m {
	case InputChar, OutputChar:
		return "1M chars"
	case InputAudioSecond, OutputAudioSecond, InputVideoSecond, OutputVideoSecond, SessionSecond:
		return "second"
	case PerImage:
		return "image"
	case PerRequest:
		return "request"
	}
	return "1M tokens"
}

// Price 是一个模型的标准价（不含批量、flex、priority 等折扣/加价档）。
type Price struct {
	Currency string            `json:"currency"` // "USD" | "CNY"
	Rates    map[Meter]float64 `json:"rates"`    // 计价项 → 单价（单位见 Meter.Unit）
	Tiers    []Tier            `json:"tiers,omitempty"`

	Source     string `json:"source"`               // models.dev / litellm / models.dev+litellm / vox
	Ref        string `json:"ref,omitempty"`        // 来源页面（补充表必填）
	Checked    string `json:"checked,omitempty"`    // 人工核对日期（补充表）
	Unverified bool   `json:"unverified,omitempty"` // 没在官方页面核实过；Rates 可能不全或为空
	Note       string `json:"note,omitempty"`       // 免费额度、计费口径等说明
}

// Tier 是按单次请求输入长度分档的价格：输入 token 数超过 Above 时，整次请求按本档计价
// （OpenAI、Gemini、Qwen 的长上下文加价都是这种口径）。本档没列的计价项沿用基础价。
type Tier struct {
	Above int64             `json:"above"`
	Rates map[Meter]float64 `json:"rates"`
}

// Quantity 是一次调用在各计价项上的原始用量：token 数、秒数、字符数、张数……（不用除以 Scale）。
type Quantity map[Meter]float64

// ErrNotPriced：用量里有某个计价项，但价格表里没有它的单价——宁可报错也不按 0 记账。
var ErrNotPriced = errors.New("catalog: meter not priced")

// Rate 返回某计价项在给定输入长度下的单价。
func (p *Price) Rate(m Meter, inputTokens int64) (float64, bool) {
	if t := p.tier(inputTokens); t != nil {
		if r, ok := t.Rates[m]; ok {
			return r, true
		}
	}
	r, ok := p.Rates[m]
	return r, ok
}

func (p *Price) tier(inputTokens int64) *Tier {
	var best *Tier
	for i := range p.Tiers {
		t := &p.Tiers[i]
		if inputTokens > t.Above && (best == nil || t.Above > best.Above) {
			best = t
		}
	}
	return best
}

// Cost 按用量算钱，币种是 p.Currency。分档以 q[Input]+q[CacheRead] 为输入长度。
// 用量里出现没定价的计价项（且用量非 0）时返回 ErrNotPriced。
func (p *Price) Cost(q Quantity) (float64, error) {
	in := int64(q[Input] + q[CacheRead])
	meters := make([]Meter, 0, len(q))
	for m := range q {
		meters = append(meters, m)
	}
	sort.Slice(meters, func(i, j int) bool { return meters[i] < meters[j] }) // 浮点求和顺序固定
	var total float64
	for _, m := range meters {
		n := q[m]
		if n == 0 {
			continue
		}
		r, ok := p.Rate(m, in)
		if !ok {
			return 0, fmt.Errorf("%w: %s", ErrNotPriced, m)
		}
		total += n * r / m.Scale()
	}
	return total, nil
}

// CostUsage 是 token 计价模型的便捷入口：把 contract.Usage 当作输入/输出 token 计价。
func (p *Price) CostUsage(u contract.Usage) (float64, error) {
	return p.Cost(Quantity{Input: float64(u.InputTokens), Output: float64(u.OutputTokens)})
}
