package desktop

import (
	"errors"
	"strings"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/routing"
)

// FormatInfo 与插件端口使用同一套类型、语种和声音采样率。
type FormatInfo struct {
	Kind     string `json:"kind"`
	Language string `json:"language,omitempty"`
	Rate     int    `json:"rate,omitempty"`
}

func formatInfo(i routing.Info, rate int) FormatInfo {
	return FormatInfo{Kind: plugin.KindName(i.Kind), Language: i.Language, Rate: rate}
}

type ProcessorInfo struct {
	ID     string     `json:"id"`
	Input  FormatInfo `json:"input"`
	Output FormatInfo `json:"output"`
}

// OutputPlan 只给本机宿主看。Index 是本机建议的路径，-1 表示没有可用路径。
// 协商订阅仍须等待网络确认。正式绑定不接收预检结果，会重新核对全部授权。
type OutputPlan struct {
	Revision         uint64               `json:"revision"`
	Input            uint64               `json:"input"`
	Elapsed          routing.Timing       `json:"elapsed"`
	NeedsNegotiation bool                 `json:"needsNegotiation"`
	Reuse            bool                 `json:"reuse"`
	Index            int                  `json:"index"`
	Reason           string               `json:"reason"`
	Paths            []OutputPath         `json:"paths"`
	Unavailable      []UnavailableProfile `json:"unavailable,omitempty"`
}

type UnavailableProfile struct {
	Profile string `json:"profile"`
	Problem string `json:"problem"`
}

type OutputPath struct {
	Steps    []OutputStep   `json:"steps"`
	Timing   routing.Timing `json:"timing"`
	Excluded string         `json:"excluded,omitempty"`
}

type OutputStep struct {
	Processor string          `json:"processor,omitempty"`
	Profile   string          `json:"profile,omitempty"`
	Input     FormatInfo      `json:"input"`
	Output    FormatInfo      `json:"output"`
	Elapsed   routing.Timing  `json:"elapsed"`
	Payment   routing.Payment `json:"payment"`
}

func (k processKey) describe(input FormatInfo, elapsed routing.Timing) OutputStep {
	step := OutputStep{Input: input, Output: formatInfo(k.want, k.rate), Elapsed: elapsed, Payment: k.payment}
	if k.variant == "processor" {
		step.Processor = strings.TrimPrefix(k.model, "processor/")
	} else {
		step.Profile = k.model
	}
	return step
}

// 正在运行的订阅使用自己实际取得的样本。预检时的历史估算不当作本次实测。
func (r *localResult) currentPath() *OutputPath {
	path := &OutputPath{Timing: r.stream.elapsed(), Steps: make([]OutputStep, 0, len(r.steps))}
	for _, p := range r.steps {
		format := formatInfo(p.input.info(), p.input.Rate)
		path.Steps = append(path.Steps, p.key.describe(format, p.timing.sample.Current()))
	}
	return path
}

func (c *Core) planOutput(b outputBinding) (OutputPlan, error) {
	var out OutputPlan
	if b.Stream == 0 {
		return out, errors.New("预检需要指定输入流")
	}
	candidates, err := c.outputTransforms(b)
	if err != nil {
		return out, err
	}
	h := c.plugins
	h.mu.Lock()
	defer h.mu.Unlock()
	_, sub, s, err := h.lookupBinding(b)
	if err != nil {
		return out, err
	}
	out = OutputPlan{
		Revision: sub.revision, Input: s.ID, Elapsed: s.elapsed(), NeedsNegotiation: sub.negotiation != "",
		Index: -1, Paths: []OutputPath{}, Unavailable: candidates.unavailable,
	}
	if len(candidates.allowed) == 0 && len(candidates.unavailable) > 0 {
		out.Reason = candidates.unavailable[0].Problem
		return out, nil
	}
	plan, err := h.prepareOutput(sub, s, candidates.allowed...)
	if err != nil && !errors.Is(err, routing.ErrNoRoute) {
		return out, err
	}
	out.Index, out.Reason, out.Reuse = plan.decision.Index, plan.decision.Reason, plan.reuse
	for _, p := range plan.decision.Paths {
		path := OutputPath{Timing: p.Timing, Excluded: p.Excluded, Steps: []OutputStep{}}
		for _, step := range p.Steps {
			m := step.(routing.Model)
			t := plan.byModel[m]
			path.Steps = append(path.Steps, t.key().describe(formatInfo(m.Input, t.inputRate), m.Elapsed))
		}
		out.Paths = append(out.Paths, path)
	}
	return out, nil
}
