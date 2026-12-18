package desktop

import (
	"context"
	"errors"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// Processor 是 Go 宿主提供的一项本机能力。注册不授权使用。Run 只接收
// 本次选中的输入，交付后的帧只读。最后一个需求离开时必须响应 ctx 取消。
// 输入、输出是单声道 PCM16 时填写相应采样率。其他类型的采样率留零。
type Processor struct {
	Input, Output         routing.Info
	InputRate, OutputRate int
	Run                   func(ctx context.Context, input <-chan contract.Frame, emit func(contract.Frame) error) error
}

func (p Processor) valid() bool {
	valid := func(i routing.Info, rate int) bool {
		kind := plugin.KindName(i.Kind)
		return kind != "" && plugin.Language(i.Language) && plugin.ValidRate(kind, rate)
	}
	return p.Run != nil && p.Input != p.Output && valid(p.Input, p.InputRate) && valid(p.Output, p.OutputRate)
}

func (p Processor) transform(id string) localTransform {
	return localTransform{
		name: id, variant: "processor", inputRate: p.InputRate, rate: p.OutputRate,
		model: routing.Model{At: localNode, Name: "processor/" + id, Input: p.Input, Output: p.Output, Available: true, Authorized: true, Payment: routing.Own},
		open: func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (localRun, error) {
			return func() error { return p.Run(ctx, in, emit) }, nil
		},
	}
}

// outputBinding 只接收宿主授权。插件消息中没有可指定模型或处理器的字段。
type outputBinding struct {
	ID, Port             string
	Revision, Stream     uint64
	Profiles, Processors []string
}

func (s *subscription) info() RequestInfo {
	i := RequestInfo{UsePersonalLanguage: s.personal, Port: s.port, Language: s.language, Target: s.target, Revision: s.revision, Stream: s.stream, Problem: s.problem, Rate: s.rate, Source: s.source, Profile: s.profile}
	if s.required != nil {
		i.Input = s.required.ID
	}
	if s.pending != nil {
		i.Input = s.pending.plan.input.ID
		i.Pending = true
	}
	if s.result != nil {
		i.Input = s.result.input.ID
		i.Reason = s.result.reason
		i.Path = s.result.currentPath()
	}
	return i
}

// 校验完成到登记之间不能让新的需求、进程或同名输入沿用旧授权。
func (h *pluginHost) lookupBinding(b outputBinding) (*process, *subscription, *liveStream, error) {
	p := h.plugins[b.ID]
	if h.closed || p == nil || p.run == nil || p.run.ctx.Err() != nil {
		return nil, nil, nil, errors.New("插件已停止")
	}
	r := p.run
	sub := r.requests[b.Port]
	if sub == nil || sub.revision != b.Revision {
		return nil, nil, nil, errors.New("接收目标已改变，请重新选择")
	}
	s := h.streams[b.Stream]
	if b.Stream != 0 {
		if s == nil || s.closed {
			return nil, nil, nil, errors.New("这一路内容已结束")
		}
		if sub.personal && sub.language == "" {
			return nil, nil, nil, errNoPersonalLanguage
		}
		if sub.required != nil && sub.required != s {
			return nil, nil, nil, errors.New("输入与插件本次请求不符")
		}
	}
	return r, sub, s, nil
}

func (c *Core) bindOutput(b outputBinding) error {
	candidates, err := c.outputTransforms(b)
	if err != nil {
		return err
	}
	if len(candidates.allowed) == 0 && len(candidates.unavailable) > 0 {
		return errors.New(candidates.unavailable[0].Problem)
	}
	err = c.plugins.bind(b.ID, b.Port, b.Revision, b.Stream, candidates.allowed...)
	if errors.Is(err, routing.ErrNoRoute) && len(candidates.unavailable) > 0 {
		return errors.New(candidates.unavailable[0].Problem)
	}
	return err
}

type outputTransforms struct {
	allowed     []localTransform
	unavailable []UnavailableProfile
}

// 预检和绑定只解析宿主显式指定的能力。不可用的模型保留原因以供宿主检查。
func (c *Core) outputTransforms(b outputBinding) (outputTransforms, error) {
	var result outputTransforms
	if len(b.Processors)+len(b.Profiles) == 0 {
		return result, nil
	}
	if b.Stream == 0 {
		return result, errors.New("撤销订阅时不能指定处理能力")
	}
	h := c.plugins
	h.mu.Lock()
	_, sub, _, err := h.lookupBinding(b)
	if err != nil {
		h.mu.Unlock()
		return result, err
	}
	lang, spoken := sub.language, sub.port.Kind == plugin.KindName(routing.Voice)
	h.mu.Unlock()

	// 读取配置、检查模型均在宿主锁外，开会话前另行复核配置快照。
	seen := make(map[string]bool)
	for _, id := range b.Processors {
		proc, ok := c.opts.Processors[id]
		if !ok || seen[id] {
			return result, errors.New("处理器未注册或重复")
		}
		seen[id] = true
		result.allowed = append(result.allowed, proc.transform(id))
	}
	clear(seen)
	for _, profile := range b.Profiles {
		if profile == "" || seen[profile] {
			return result, errors.New("模型名称为空或重复")
		}
		seen[profile] = true
		if lang == "" {
			return result, errors.New("使用翻译模型需要明确目标语种")
		}
		// 译文总是候选，可以再交给获准的其他处理。需求要语音时才加上译音。
		variants := []string{translateCaptions}
		if spoken {
			variants = []string{translateVoice, translateCaptions}
		}
		var problem error
		for _, variant := range variants {
			t, err := c.translation(profile, lang, variant)
			if err == nil {
				result.allowed = append(result.allowed, t)
			} else if problem == nil {
				problem = err
			}
		}
		if problem != nil {
			result.unavailable = append(result.unavailable, UnavailableProfile{Profile: profile, Problem: problem.Error()})
		}
	}
	return result, nil
}

func (h *pluginHost) prepareOutput(sub *subscription, input *liveStream, allowed ...localTransform) (*localPlan, error) {
	if sub.negotiation != "" && (sub.pending != nil || sub.result != nil) {
		return nil, errors.New("这次协商已选择来源，请先撤销原绑定")
	}
	want := routing.Info{Kind: plugin.Kind(sub.port.Kind), Language: sub.language}
	if want.Language == "" && want.Kind == input.info().Kind {
		want.Language = input.Language
	}
	return h.prepare(input, want, sub.rate, allowed...)
}

func (h *pluginHost) unbind(r *process, sub *subscription) []*localProcess {
	if sub.stream == 0 && sub.pending == nil {
		return nil
	}
	result, old := sub.result, sub.stream
	// 先清除引用。释放最后一份使用权可能递归撤回依赖该结果的其他订阅。
	sub.pending, sub.result, sub.stream = nil, nil, 0
	sub.source, sub.profile = "", ""
	if sub.personal {
		sub.language = h.personalLanguage
	}
	sub.revision = h.number()
	h.queue(r, delivery{msg: plugin.Message{Op: "end", ID: sub.port.ID, Stream: old}})
	if result != nil {
		return result.detachLocked()
	}
	return nil
}

func (h *pluginHost) bind(id, port string, revision, stream uint64, allowed ...localTransform) error {
	h.mu.Lock()
	r, sub, s, err := h.lookupBinding(outputBinding{ID: id, Port: port, Revision: revision, Stream: stream})
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if stream == 0 {
		// 同时作废尚在核对模型、还未登记的授权。
		if sub.stream == 0 && sub.pending == nil {
			sub.revision = h.number()
			if sub.negotiation != "" {
				// 还没选择来源时也能明确拒绝，不必等对方的协商超时。
				h.queue(r, delivery{msg: plugin.Message{Op: "end", ID: sub.port.ID}})
			}
		}
		sub.problem = ""
		wait := h.unbind(r, sub)
		h.signal()
		h.mu.Unlock()
		waitProcesses(wait)
		return nil
	}
	plan, err := h.prepareOutput(sub, s, allowed...)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if sub.negotiation != "" {
		defer h.mu.Unlock()
		return h.proposeOutput(r, sub, plan)
	}
	result, err := h.activate(plan, plan.decision.Index, plan.decision.Reason)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if sub.result != nil && sub.result.input == s && sub.result.stream == result.stream {
		// 保留原来的绑定和队列，归还刚才预留的重复引用。
		result.detachLocked()
		result = sub.result
		h.mu.Unlock()
		return h.confirmBinding(r, sub, result)
	}
	// 必须在允许第一帧进入之前登记去向，打开模型时不持有宿主锁。
	result.exposeLocked()
	wait := h.unbind(r, sub)
	if s.closed || result.stream.closed || r.ctx.Err() != nil {
		wait = append(wait, result.detachLocked()...)
		h.mu.Unlock()
		waitProcesses(wait)
		return errors.New("插件或所选来源已停止")
	}
	h.attachOutput(r, sub, result)
	h.mu.Unlock()
	waitProcesses(wait)
	return h.confirmBinding(r, sub, result)
}

func (h *pluginHost) attachOutput(r *process, sub *subscription, result *localResult) {
	sub.pending = nil
	if sub.personal {
		// 替换旧绑定时 unbind 可能已经读到新偏好。本次授权仍对应实际选中的语种。
		sub.language = result.stream.Language
	}
	sub.result, sub.stream, sub.revision, sub.problem = result, result.stream.ID, h.number(), ""
	if sub.port.Scope == plugin.Local {
		for _, line := range result.stream.lines {
			h.deliver(r, sub, result.stream, line.Value)
		}
	}
	h.signal()
}

func (h *pluginHost) confirmBinding(r *process, sub *subscription, result *localResult) error {
	err := result.ready()
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub.result != result || r.p.run != r || r.requests[sub.port.ID] != sub || r.ctx.Err() != nil {
		if err != nil {
			return err
		}
		return errors.New("订阅已变更或停止")
	}
	if err != nil {
		sub.problem = "本机处理未能启动，请检查配置和权限"
		h.unbind(r, sub)
		h.signal()
		return err
	}
	return nil
}
