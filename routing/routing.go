// Package routing 按可取得的信息、通道和处理能力选择端到端路径。
// 这里只计算，不建立连接、不调模型，也不替参与方决定传输或付费权限。
package routing

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Source 标识一份输入。Track 是能确认同源的流或发言标识，不是插件名或显示昵称。
// 单独抓取的混合音轨应使用自己的标识，不能冒充某个已知说话人。
type Source struct {
	Session   string
	Origin    string // 信息产生的位置，可以是第三方应用中的来源
	Speaker   string // 已知时填写，混音可以未知
	Track     string
	Utterance string // 原始发言标识，不能用两次模型各自生成的句子编号代替
}

// SameUtterance 仅在原始发言有共同标识、来源也一致时允许跨通道关联。
// 只确定了同一条音轨仍可为整条流选路，但不应用来合并某两句。
func (s Source) SameUtterance(other Source) bool {
	return s.Session != "" && s.Origin != "" && s.Track != "" && s.Utterance != "" && s == other
}

// Content 表示通道能传什么。本机能显示字幕并不授予传输权限。
type Content uint32

const (
	Voice Content = 1 << iota
	Captions
	Control
	Text
	Image
)

// Info 在每一步只有一种信息，语种是信息的一部分。未知语种用空串，不作通配符。
type Info struct {
	Kind     Content
	Language string
}

func (i Info) valid() bool {
	return i.Kind != 0 && i.Kind&(i.Kind-1) == 0
}

// Demand 只描述接收者需要的结果。切换显示位置不改变这份需求。
type Demand struct {
	Source   Source
	Receiver string
	Want     Info
}

// Input 是某处已取得的信息。ID 区分同源的多份输入，如不同通道收到的副本。
// Elapsed 从原始信息产生算起，含第三方已完成的传输或处理，未知时留空。
type Input struct {
	ID      string
	At      string
	Source  Source
	Info    Info
	Elapsed Timing
}

// Original 使用信息产生时刻作为计时起点。已接收的副本不能套用这个零耗时。
func Original(s Source, info Info) Input {
	start := Delay{Basis: Measured}
	return Input{ID: s.Track, At: s.Origin, Source: s, Info: info, Elapsed: Timing{First: start, Final: start}}
}

// Hop 是一个单向通道。ID 由接入方分配，同方向的并行通道必须能分别指认。
type Hop struct {
	ID       string
	From, To string
	Supports Content
	Only     Info // 非零时只传这一种信息，语种也要匹配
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

// Model 是一次已按输入输出检查过的转换。Name 可用本机别名，无需公开厂商或密钥。
// Via 非空时只允许从这一条上行接入，例如服务器只授权该通道使用指定模型。
type Model struct {
	At, Name   string
	Input      Info
	Output     Info
	Via        string
	Payment    Payment
	Available  bool
	Authorized bool
	AtLimit    bool
	Elapsed    Timing
}

// Step 是 Hop 或 Model 的值。传输只改变位置，处理只改变信息。
type Step interface{ routingStep() }

func (Hop) routingStep()   {}
func (Model) routingStep() {}

// Path 保留具体输入和有序步骤。无需知道应用名称、功能名或最终显示位置。
type Path struct {
	Input Input
	Steps []Step
}

func (p Path) String() string {
	names := []string{p.Input.ID}
	for _, step := range p.Steps {
		switch s := step.(type) {
		case Hop:
			names = append(names, s.ID)
		case Model:
			names = append(names, s.Name+" ("+string(s.Payment)+")")
		}
	}
	return strings.Join(names, " → ")
}

type Assessment struct {
	Path
	Timing   Timing
	Excluded string
}

type Decision struct {
	Index  int // 对应传入的路径下标。-1 表示全被排除
	Paths  []Assessment
	Reason string
}

var ErrNoRoute = errors.New("routing: 没有获准且可达的路线")

// Choose 先检查完整路径，再按首条可用信息、定稿的时间排序。
// 已知时间优先。都未知时只比较同一输入且缺失相同步骤的分段，其余按声明顺序。
func Choose(d Demand, paths []Path, samples Samples) (Decision, error) {
	out := Decision{Index: -1, Paths: make([]Assessment, len(paths))}
	for i, p := range paths {
		timing, reason := assess(d, p)
		if reason == "" && len(samples) > 0 {
			if observed, ok := samples[p.ID()]; ok {
				if !observed.Valid() {
					reason = "端到端样本无效"
				} else if observed != (Timing{}) {
					timing = timing.withSample(observed)
				}
			}
		}
		out.Paths[i] = Assessment{Path: p, Timing: timing, Excluded: reason}
		if reason == "" && (out.Index < 0 || earlier(timing, out.Paths[out.Index].Timing)) {
			out.Index = i
		}
	}
	if out.Index < 0 {
		out.Reason = noRouteReason(out.Paths)
		return out, ErrNoRoute
	}
	chosen := out.Paths[out.Index]
	switch {
	case chosen.Timing.First.Known():
		out.Reason = fmt.Sprintf("%s，首条 %s，定稿 %s", chosen.Path, chosen.Timing.First, chosen.Timing.Final)
	case chosen.Timing.Final.Known():
		out.Reason = fmt.Sprintf("%s，首条时间未知，定稿 %s", chosen.Path, chosen.Timing.Final)
	case out.compareSegments():
		out.Reason = out.Paths[out.Index].Path.String() + "，端到端时间未知，按相同未知项之外的首条耗时选择"
	default:
		out.Reason = chosen.Path.String() + "，端到端时间未知，按可用顺序选择"
	}
	return out, nil
}

// 只汇总本机评估产生的固定文案，按首次出现的顺序展示。路径和模型名可能含私密标识。
func noRouteReason(paths []Assessment) string {
	if len(paths) == 0 {
		return "现有输入、通道和模型无法连成满足需求的完整路径"
	}
	var reasons []string
	var suffix string
	for _, p := range paths {
		if slices.Contains(reasons, p.Excluded) {
			continue
		}
		if len(reasons) == 3 {
			suffix = "等"
			break
		}
		reasons = append(reasons, p.Excluded)
	}
	return "候选路径均被排除，" + strings.Join(reasons, "、") + suffix
}

func assess(d Demand, p Path) (Timing, string) {
	invalid := func(why string) (Timing, string) { return Timing{}, why }
	in := p.Input
	if in.ID == "" || in.At == "" || !in.Info.valid() || d.Source.Session == "" || d.Source.Track == "" || d.Source.Origin == "" || d.Receiver == "" || !d.Want.valid() {
		return invalid("缺少来源、接收方、信息或输入标识")
	}
	if in.Source != d.Source {
		return invalid("无法确认是同一份输入")
	}
	if !in.Elapsed.Valid() {
		return invalid("输入耗时无效")
	}
	at, info, t, via := in.At, in.Info, in.Elapsed, ""
	for _, step := range p.Steps {
		switch s := step.(type) {
		case Hop:
			switch {
			case s.ID == "" || s.From != at || s.To == "" || s.To == at:
				return invalid("通道标识、方向或可达范围不符")
			case s.Supports&info.Kind == 0 || s.Only != (Info{}) && s.Only != info:
				return invalid("通道不能传送这类信息")
			case s.Allowed&info.Kind == 0:
				return invalid("未授权传送这类信息")
			case !s.Delay.Valid():
				return invalid("传输时间无效")
			}
			t = t.plus(s.Delay)
			at, via = s.To, s.ID
		case Model:
			switch {
			case s.At != at || s.Via != "" && s.Via != via:
				return invalid("信息无法经指定通道送到调用方")
			case s.Input != info || !s.Output.valid() || s.Input == s.Output:
				return invalid("模型的输入输出不符")
			case !s.Available || s.Name == "":
				return invalid("模型不可用")
			case !s.Authorized:
				return invalid("调用或额度未获授权")
			case s.AtLimit:
				return invalid("模型并发或用量已达上限")
			case s.Payment == Own && at != d.Source.Origin && at != d.Receiver:
				return invalid("个人设备不能替他人调用模型")
			case s.Payment != Own && s.Payment != Service && s.Payment != Delegated:
				return invalid("缺少可用的额度来源")
			case !s.Elapsed.Valid():
				return invalid("处理时间无效")
			}
			t = t.Add(s.Elapsed)
			info, via = s.Output, ""
		default:
			return invalid("无法识别的处理步骤")
		}
		if !t.Valid() {
			return invalid("端到端时间溢出")
		}
	}
	if at != d.Receiver || info != d.Want {
		return invalid("未在接收方得到所需的信息或语种")
	}
	return t, ""
}
