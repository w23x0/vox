// Package routing 按一次翻译需求比较可用的端到端路线。这里只计算，
// 不建立连接、不调模型，也不替两端决定是否允许发送内容或付费。
package routing

import (
	"errors"
	"fmt"
)

// Source 标识一份输入。Track 是能确认同源的流或发言标识，不是插件名或显示昵称。
// 单独抓取的混合音轨应使用自己的标识，不能冒充某个已知说话人。
type Source struct {
	Session   string
	Origin    string // 原声产生的位置，可以是第三方应用中的来源
	Speaker   string // 已知时填写，混音可以未知
	Track     string
	Utterance string // 应用能确认的原始发言标识，不能用两次模型各自生成的句子编号代替
}

// SameUtterance 仅在原始发言有共同标识、来源也一致时允许跨通道关联。
// 只确定了同一条音轨仍可为整条流选路，但不应用来合并某两句。
func (s Source) SameUtterance(other Source) bool {
	return s.Session != "" && s.Origin != "" && s.Track != "" && s.Utterance != "" && s == other
}

// Demand 的接收者只声明自己需要的语种。切换显示位置不改变这份需求。
type Demand struct {
	Source   Source
	Receiver string
	Language string
}

// Content 表示通道能传什么。本机能显示字幕并不授予传输权限。
type Content uint8

const (
	Voice Content = 1 << iota
	Captions
	Control
)

// Hop 是一个单向通道。第三方应用已送达的音频也应计入从产生到接收的时间。
// 拆开物理能力与授权，以便断线或撤权时只重算受影响的路线。
type Hop struct {
	From, To string
	Supports Content
	Allowed  Content
	Delay    Delay
}

// Payment 指定实际调用使用的额度。每个选项只能有一个来源，不允许在执行时换用另一方。
type Payment string

const (
	Own       Payment = "own"
	Service   Payment = "service"
	Delegated Payment = "delegated"
)

type Model struct {
	At         string
	Name       string
	Payment    Payment
	Available  bool
	Authorized bool
	AtLimit    bool // 当前并发或用量已到上限
}

// Path 从同一原声出发。Voice 是调用模型之前的传输，Text 是出字之后的传输。
// Model 为空时，表示源端已经有译文，Elapsed 记录从原声到这份译文的耗时。
type Path struct {
	ID       string
	Source   Source
	Language string
	Voice    []Hop
	Model    *Model
	Elapsed  Timing // 在调用方从拿到原声到出字的耗时
	Observed Timing // 可选，同一条完整路径的近期端到端样本（优先于分段估计）
	Text     []Hop
}

type Assessment struct {
	ID       string
	Timing   Timing
	Excluded string
}

type Decision struct {
	Index  int // 对应传入的路径下标。-1 表示全被排除
	Paths  []Assessment
	Reason string
}

var ErrNoRoute = errors.New("routing: 没有获准且可达的路线")

// Choose 先检查完整路径，再按首条可用译文、定稿的时间排序。
// 已知时间优先。相同或都未知时保持调用方的优先顺序，因此缺数据也不会被当作零延迟。
func Choose(d Demand, paths []Path) (Decision, error) {
	out := Decision{Index: -1, Paths: make([]Assessment, len(paths))}
	for i, p := range paths {
		timing, reason := assess(d, p)
		out.Paths[i] = Assessment{ID: p.ID, Timing: timing, Excluded: reason}
		if reason != "" {
			continue
		}
		if out.Index < 0 || earlier(timing, out.Paths[out.Index].Timing) {
			out.Index = i
		}
	}
	if out.Index < 0 {
		out.Reason = ErrNoRoute.Error()
		return out, ErrNoRoute
	}
	chosen := out.Paths[out.Index]
	switch {
	case chosen.Timing.First.Known():
		out.Reason = fmt.Sprintf("%s，首条译文 %s，定稿 %s", chosen.ID, chosen.Timing.First, chosen.Timing.Final)
	case chosen.Timing.Final.Known():
		out.Reason = fmt.Sprintf("%s，首条译文时间未知，定稿 %s", chosen.ID, chosen.Timing.Final)
	default:
		out.Reason = chosen.ID + "，端到端时间未知，按可用顺序选择"
	}
	return out, nil
}

func assess(d Demand, p Path) (Timing, string) {
	invalid := func(why string) (Timing, string) { return Timing{}, why }
	if p.ID == "" || d.Source.Session == "" || d.Source.Track == "" || d.Source.Origin == "" || d.Receiver == "" || d.Language == "" {
		return invalid("缺少来源、接收方、语种或路线标识")
	}
	if p.Source != d.Source {
		return invalid("无法确认是同一份输入")
	}
	if p.Language != d.Language {
		return invalid("译文语种不匹配")
	}
	if !p.Elapsed.Valid() {
		return invalid("出字时间无效")
	}
	at := d.Source.Origin
	t := p.Elapsed
	walk := func(hops []Hop, kind Content) string {
		for _, h := range hops {
			switch {
			case h.From != at || h.To == "" || h.To == at:
				return "通道方向或可达范围不符"
			case h.Supports&kind == 0:
				if kind == Voice {
					return "通道不能传语音"
				}
				return "通道不能传字幕"
			case h.Allowed&kind == 0:
				if kind == Voice {
					return "未授权传语音"
				}
				return "未授权传字幕"
			case !h.Delay.Valid():
				return "传输时间无效"
			}
			t = t.plus(h.Delay)
			if !t.Valid() {
				return "端到端时间溢出"
			}
			at = h.To
		}
		return ""
	}
	if why := walk(p.Voice, Voice); why != "" {
		return invalid(why)
	}
	if m := p.Model; m != nil {
		switch {
		case m.At != at:
			return invalid("原声无法送到调用方")
		case !m.Available || m.Name == "":
			return invalid("模型不可用")
		case !m.Authorized:
			return invalid("调用或额度未获授权")
		case m.AtLimit:
			return invalid("模型并发或用量已达上限")
		case m.Payment == Own && at != d.Source.Origin && at != d.Receiver:
			return invalid("个人设备不能替他人调用模型")
		case m.Payment != Own && m.Payment != Service && m.Payment != Delegated:
			return invalid("缺少可用的额度来源")
		}
	} else if len(p.Voice) > 0 {
		return invalid("收到原声后缺少翻译步骤")
	}
	if why := walk(p.Text, Captions); why != "" {
		return invalid(why)
	}
	if at != d.Receiver {
		return invalid("译文无法送达接收方")
	}
	if p.Observed != (Timing{}) {
		if !p.Observed.Valid() {
			return invalid("端到端样本无效")
		}
		t = p.Observed
	}
	return t, ""
}
