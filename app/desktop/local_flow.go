package desktop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

const localNode = "desktop"

// 一次请求只带宿主为这一条输入批准的转换。插件协议不能提供这些参数。
// open 在选路之后、宿主锁外执行。run 持有打开的资源，直到返回或 ctx 取消。
type localTransform struct {
	model      routing.Model
	origin     *liveStream
	autoSource bool // 自动识别输入语种的处理可以接收已注明语种的同类型输入
	inputRate  int
	name       string // 结果的显示名
	rate       int    // 声音结果的采样率
	variant    string // 影响结果的其他参数，例如是否同时生成译音
	config     *built
	generation uint64      // 同名模型重新打开后不能沿用旧调用
	current    func() bool // 候选等待确认时配置可能已经改变
	open       func(context.Context, <-chan contract.Frame, func(contract.Frame) error) (localRun, error)
	also       []localTransform // 同一次调用还会产生的其他类别，各自成流，只用其产出说明
}

type localRun func() error

// localPlan 在本次授权的输入和能力内列出可用处理。准备过程不持有流、不打开模型。
// 若协商跨越多次宿主调用，执行前还要复查原订阅、输入和授权版本。
type localPlan struct {
	input    *liveStream
	byModel  map[routing.Model]localTransform
	decision routing.Decision
	reuse    bool
}

// 处理表属于这一次打开的流。即使两个插件声称相同的来源、轨道、会话也不合并。
type processKey struct {
	model      string
	payment    routing.Payment
	want       routing.Info
	rate       int
	variant    string
	config     *built
	generation uint64
}

type localProcess struct {
	input       *liveStream
	outputs     []*processOutput // 第一项是发起这次调用的需求，其余来自 localTransform.also
	users       int
	ctx         context.Context
	stop        context.CancelCauseFunc
	frames      chan contract.Frame
	ready, done chan struct{}
	openErr     error // ready 关闭后读取
}

// 一次调用可产出多类信息，例如译文和译音。每类单独成流、计时和授权，
// 只有被选中的那一类会交付。
type processOutput struct {
	*localProcess
	transform localTransform
	key       processKey
	timing    localTiming
	stream    *liveStream
}

// 一份需求拥有其路径上每次处理的一份使用权。直接绑定现成流时路径为空，
// 读取结果的授权不包含维持采集或继续付费的授权。
type localResult struct {
	id            uint64
	host          *pluginHost
	stream        *liveStream
	input         *liveStream
	reason        string
	steps         []*processOutput
	exposed       bool
	releaseSource func()
	once          sync.Once
}

func (s *liveStream) info() routing.Info {
	return routing.Info{Kind: plugin.Kind(s.Kind), Language: s.Language}
}

// resolve 在 h.mu 内选路并预留处理。实际接收点是本机，向哪个端口或视图
// 交付是另外的逐项授权。这里既不搜索其他插件的流，也不推断任何传输通道。
func (h *pluginHost) resolve(input *liveStream, want routing.Info, allowed ...localTransform) (*localResult, error) {
	plan, err := h.prepare(input, want, 0, allowed...)
	if err != nil {
		return nil, err
	}
	return h.activate(plan, plan.decision.Index, plan.decision.Reason)
}

func (h *pluginHost) prepare(input *liveStream, want routing.Info, wantRate int, allowed ...localTransform) (*localPlan, error) {
	if h.closed || input == nil || input.closed {
		return nil, errors.New("这一路内容已结束")
	}
	in := routing.Input{ID: strconv.FormatUint(input.ID, 10), At: localNode, Source: input.source, Info: input.info(), Elapsed: input.elapsed()}
	net := routing.Network{Inputs: []routing.Input{in}}
	byModel := make(map[routing.Model]localTransform, len(allowed))
	for _, t := range allowed {
		t = t.from(input, in.Info)
		t.model.Elapsed = h.timings.estimate(t)
		m := t.model
		if m.At != localNode || m.Via != "" || m.Payment != routing.Own || t.open == nil ||
			plugin.KindName(m.Output.Kind) == "" || !plugin.Language(m.Output.Language) ||
			(m.Output.Kind == routing.Voice && (t.rate < 8000 || t.rate > 192000)) || (m.Output.Kind != routing.Voice && t.rate != 0) {
			return nil, errors.New("本机转换的地点、额度、输出格式或实现无效")
		}
		net.Models = append(net.Models, m)
		byModel[m] = t
	}
	d := routing.Demand{Source: in.Source, Receiver: localNode, Want: want}
	paths, err := net.Candidates(d)
	if err != nil {
		return nil, err
	}
	// 先复用已经在处理、且本次仍获准的完整路径。不能因为另一个
	// 模型的旧样本更快，就让相同的订阅重复发起调用。
	var reusable, available []routing.Path
	var excluded []routing.Assessment
	for _, path := range paths {
		src, rate := input, input.Rate
		problem := ""
		for _, step := range path.Steps {
			t := byModel[step.(routing.Model)]
			if t.inputRate != 0 && t.inputRate != rate {
				problem = fmt.Sprintf("处理需要 %d Hz，实际输入为 %d Hz", t.inputRate, rate)
				break
			}
			rate = t.rate
			if src != nil {
				if proc := src.processing[t.key()]; proc != nil && proc.ctx.Err() == nil {
					src = proc.stream
				} else {
					src = nil
				}
			}
		}
		if problem == "" && wantRate != 0 && wantRate != rate {
			problem = fmt.Sprintf("接收方需要 %d Hz，实际输出为 %d Hz", wantRate, rate)
		}
		if problem != "" {
			excluded = append(excluded, routing.Assessment{Path: path, Excluded: problem})
			continue
		}
		available = append(available, path)
		if src != nil && len(path.Steps) != 0 {
			reusable = append(reusable, path)
		}
	}
	decision, err := routing.Choose(d, reusable, nil)
	reuse := err == nil
	if reuse {
		decision.Reason = "复用已获准的处理，" + decision.Reason
	} else {
		decision, err = routing.Choose(d, available, nil)
	}
	if err != nil {
		switch {
		case len(available) == 0 && len(excluded) > 0:
			decision.Reason = excluded[0].Excluded
		case len(paths) == 0:
			decision.Reason = "所选输入和处理能力无法提供接收方要求的内容类型或语种"
		}
		err = fmt.Errorf("%w，%s", routing.ErrNoRoute, decision.Reason)
	}
	decision.Paths = append(decision.Paths, excluded...)
	return &localPlan{input: input, byModel: byModel, decision: decision, reuse: reuse}, err
}

func (h *pluginHost) activate(plan *localPlan, index int, reason string) (*localResult, error) {
	// 复用已有处理也要检查本次授权。在创建或引用任一步之前核对整条路径。
	for _, step := range plan.decision.Paths[index].Steps {
		if valid := plan.byModel[step.(routing.Model)].current; valid != nil && !valid() {
			return nil, errors.New("模型配置已改变，请重新选择")
		}
	}
	result := &localResult{id: h.number(), host: h, stream: plan.input, input: plan.input, reason: reason}
	var previous *processOutput
	for _, step := range plan.decision.Paths[index].Steps {
		// Network 没有通道，所有步骤均来自上面的明确声明。
		t := plan.byModel[step.(routing.Model)]
		s := result.stream
		key := t.key()
		p := s.processing[key]
		if p == nil {
			ctx, stop := context.WithCancelCause(h.ctx)
			proc := &localProcess{input: s, ctx: ctx, stop: stop,
				frames: make(chan contract.Frame, 100), ready: make(chan struct{}), done: make(chan struct{})}
			for _, t := range append([]localTransform{t}, t.also...) {
				o := &processOutput{localProcess: proc, transform: t, key: t.key()}
				o.stream = h.newStream(StreamInfo{Name: s.Name + " · " + t.name, Kind: plugin.KindName(o.key.want.Kind),
					Language: o.key.want.Language, Rate: o.key.rate, Session: s.Session, Source: s.Source, Received: s.Received}, s.source)
				o.stream.producer = o
				proc.outputs = append(proc.outputs, o)
				// 附带的产出不顶替已经单独运行的同类处理。
				if s.processing[o.key] == nil {
					s.processing[o.key] = o
				}
			}
			p = proc.outputs[0]
			upstream := previous
			h.workers.Go(func() { h.runProcess(proc, upstream, t) })
		}
		p.users++
		result.steps = append(result.steps, p)
		result.stream = p.stream
		previous = p
	}
	return result, nil
}

// 绑定到本次输入。附带的产出来自同一次调用，输入条件相同。
func (t localTransform) from(input *liveStream, info routing.Info) localTransform {
	t.origin = input
	if t.autoSource && t.model.Input.Kind == info.Kind && t.model.Input.Language == "" {
		t.model.Input.Language = info.Language
	}
	also := make([]localTransform, len(t.also))
	for i, a := range t.also {
		also[i] = a.from(input, info)
	}
	t.also = also
	return t
}

func (t localTransform) key() processKey {
	return processKey{t.model.Name, t.model.Payment, t.model.Output, t.rate, t.variant, t.config, t.generation}
}

func (r *localResult) ready() error {
	for _, p := range r.steps {
		<-p.ready
		if p.openErr != nil {
			return p.openErr
		}
	}
	return nil
}

// 只有获准的最终结果能被订阅，中间步骤不公开。调用方持有 h.mu。
func (r *localResult) exposeLocked() {
	if len(r.steps) > 0 {
		r.host.expose(r.stream)
		r.stream.exposures++
		r.exposed = true
	}
}

func (r *localResult) start() error {
	if err := r.ready(); err != nil {
		r.release()
		return err
	}
	h := r.host
	h.mu.Lock()
	if h.closed || r.stream.closed {
		h.mu.Unlock()
		r.release()
		return errors.New("本机处理已结束")
	}
	r.exposeLocked()
	h.mu.Unlock()
	return nil
}

// wait 只撤回这份需求。调用方取消、来源关闭和处理自然结束走相同的回收路径。
func (r *localResult) wait(ctx context.Context) error {
	defer r.release()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-r.stream.done:
		return r.stream.cause
	}
}

// 在锁内同步撤回授权和引用。进程退出、来源关闭和输出失败均可能在
// 当前处理自己的 goroutine 里触发，不得在锁内等待它完成。
func (r *localResult) detachLocked() []*localProcess {
	h := r.host
	if r.exposed {
		r.stream.exposures--
		if r.stream.exposures == 0 {
			h.conceal(r.stream)
		}
	}
	var wait []*localProcess
	for i := len(r.steps) - 1; i >= 0; i-- {
		p := r.steps[i]
		p.users--
		if p.users == 0 {
			h.endProcess(p.localProcess, context.Canceled)
			wait = append(wait, p.localProcess)
		}
	}
	return wait
}

func waitProcesses(wait []*localProcess) {
	for _, p := range wait {
		<-p.done
	}
}

// 本机独立请求还持有采集，最后一份释放后再返回。
func (r *localResult) release() {
	r.once.Do(func() {
		r.host.mu.Lock()
		wait := r.detachLocked()
		r.host.mu.Unlock()
		waitProcesses(wait)
		if r.releaseSource != nil {
			r.releaseSource()
		}
	})
}

func (h *pluginHost) endProcess(p *localProcess, cause error) {
	if first := p.outputs[0]; p.input.processing[first.key] != first {
		return
	}
	for _, o := range p.outputs {
		if p.input.processing[o.key] == o {
			delete(p.input.processing, o.key)
		}
	}
	p.stop(cause)
	for _, o := range p.outputs {
		h.endStream(o.stream, cause)
	}
}

func (h *pluginHost) runProcess(p *localProcess, upstream *processOutput, t localTransform) {
	var run localRun
	var err error
	if upstream != nil {
		select {
		case <-upstream.ready:
			err = upstream.openErr
		case <-p.ctx.Done():
			err = context.Cause(p.ctx)
		}
	}
	if err == nil {
		err = context.Cause(p.ctx)
	}
	if err == nil {
		run, err = t.open(p.ctx, p.frames, func(f contract.Frame) error {
			i := slices.IndexFunc(p.outputs, func(o *processOutput) bool { return matchesStream(o.stream.Kind, f) })
			if i < 0 {
				return errors.New("本机处理返回了未获准的内容类型")
			}
			out := p.outputs[i]
			h.mu.Lock()
			defer h.mu.Unlock()
			if p.ctx.Err() != nil {
				return context.Cause(p.ctx)
			}
			if h.timings.observe(out.transform, &out.timing, f) {
				h.signal()
			}
			h.publish(out.stream, f)
			return nil
		})
	}
	p.openErr = err
	close(p.ready)
	if err == nil {
		err = run()
	}
	h.mu.Lock()
	if p.ctx.Err() != nil {
		err = context.Cause(p.ctx)
	}
	h.endProcess(p, err)
	close(p.done)
	h.mu.Unlock()
}

func matchesStream(kind string, f contract.Frame) bool {
	switch kind {
	case "text":
		return f.Kind == contract.KindText && f.Codec == contract.CodecText && len(f.Data) > 0 && len(f.Data) <= 65536
	case "captions":
		if f.Kind == contract.KindText && f.Codec == contract.CodecCaption {
			_, err := plugin.Frame(kind, f.Data)
			return err == nil
		}
	case "voice":
		return f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16 && len(f.Data) > 0 && len(f.Data) <= 1<<20 && len(f.Data)%2 == 0
	case "image":
		return f.Kind == contract.KindImage && f.Codec == contract.CodecPNG && len(f.Data) > 0 && len(f.Data) <= 1<<20
	}
	return false
}
