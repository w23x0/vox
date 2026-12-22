package desktop

import (
	"context"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// 插件在订阅里写明翻译用的模型。来源本身就是插件要的内容时原样交付，不花模型的钱；
// 来源是声音而插件要译文或译音时，用这个模型翻一次。同一路声音、同一个模型、
// 同一种语言的多份需求共用一次调用，最后一份离开才停。

// translator 是准备好、还没开始的一次翻译。配置重建后作废，要重新准备。
type translator struct {
	key       translationKey
	inputRate int  // 模型要的采样率
	voiceRate int  // 译音的采样率，0 = 这次调用不出译音
	spoken    bool // 需求要的是译音
	valid     func() bool
	open      func(ctx context.Context, input <-chan contract.Frame, emit func(contract.Frame) error) (func() error, error)
}

// translationKey 相同才能共用调用。generation 在模型重新打开后改变，同名模型也不能沿用旧调用。
type translationKey struct {
	model, language string
	generation      uint64
}

// translation 是一次进行中的调用，由 h.mu 保护。
type translation struct {
	input       *liveStream
	key         translationKey
	outputs     []*translated // 译文，以及模型同时给的译音
	users       int
	ctx         context.Context
	stop        context.CancelCauseFunc
	frames      chan contract.Frame
	ready, done chan struct{}
	openErr     error // ready 关闭后读取
}

// translated 是一次调用的一类产出，各自成流，只有被要的那类会交付。
type translated struct {
	call   *translation
	stream *liveStream
	users  int // 有人用时才能被选作别处的来源
	clock  localTiming
}

func (c *translation) output(kind string) *translated {
	for _, o := range c.outputs {
		if o.stream.Kind == kind {
			return o
		}
	}
	return nil
}

func (t *translator) outputKind() string {
	if t.spoken {
		return plugin.KindName(routing.Voice)
	}
	return plugin.KindName(routing.Captions)
}

// translator 准备用 model 把声音翻成 language。kind 是插件要的类别，不能用译文顶替译音。
func (c *Core) translator(model, language, kind string) (*translator, error) {
	spoken := kind == plugin.KindName(routing.Voice)
	switch {
	case !spoken && kind != plugin.KindName(routing.Captions):
		return nil, errors.New("这个来源不能变成插件要的内容")
	case model == "":
		return nil, errors.New("插件没有写明翻译用的模型，只能选现成的内容")
	case language == "":
		return nil, errors.New("先选好要翻成哪种语言")
	}
	profile, err := c.modelProfile(model)
	if err != nil {
		return nil, err
	}
	binding, ok := c.tenant.BindProfile(profile)
	if !ok {
		return nil, fmt.Errorf("模型 %s 现在用不了，请检查渠道配置", model)
	}
	spec := binding.Info().Spec
	if spec == nil || spec.LiveTranslate == nil || !pipeline.MonoPCM16(spec.AudioIn) || !spec.LiveTranslate.CanSource("") {
		return nil, fmt.Errorf("模型 %s 不能做实时翻译", model)
	}
	ability := spec.LiveTranslate
	if spoken && !pipeline.MonoPCM16(spec.AudioOut) {
		return nil, fmt.Errorf("模型 %s 不能生成译音", model)
	}
	if !ability.CanTarget(language, !spoken) {
		return nil, fmt.Errorf("模型 %s 不能翻成 %s", model, language)
	}
	t := &translator{
		key:       translationKey{model, language, binding.Generation()},
		inputRate: spec.AudioIn.Rate, spoken: spoken, valid: binding.Valid,
	}
	// 不能只出文字的模型总会生成译音，已经付过费的声音也可以直接供别的需求使用。
	if spoken || pipeline.MonoPCM16(spec.AudioOut) && !ability.TextOnly && ability.CanTarget(language, false) {
		t.voiceRate = spec.AudioOut.Rate
	}
	params := pipeline.TranslationParams("", language, spoken, ability)
	t.open = func(ctx context.Context, input <-chan contract.Frame, emit func(contract.Frame) error) (func() error, error) {
		deliver := pipeline.SinkFunc(func(_ context.Context, f contract.Frame) error {
			if len(f.Data) == 0 {
				return nil // 空的声音帧没有内容可交付，不能当成处理出错
			}
			return emit(f)
		})
		captions := pipeline.To(routing.Captions, deliver)
		captions.Role = contract.CaptionTarget
		plan := pipeline.Plan{Input: pipeline.Frames(t.inputRate, input), Outputs: []pipeline.Output{captions}}
		if t.voiceRate != 0 {
			plan.Outputs = append(plan.Outputs, pipeline.To(routing.Voice, deliver))
		}
		plan.Process.Open = func(ctx context.Context, _ routing.Content, reliable bool) (*engine.Session, error) {
			s, err := binding.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Params: params, ReliableAudio: reliable})
			if errors.Is(err, engine.ErrUnknownProfile) {
				return nil, errModelChanged
			}
			return s, err
		}
		pipe, err := pipeline.StartPlan(ctx, plan)
		if err != nil {
			return nil, err
		}
		return func() error {
			err := pipe.Wait()
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if err != nil {
				return errors.New("实时翻译中断：" + explainModelError(err))
			}
			return nil
		}, nil
	}
	return t, nil
}

var errModelChanged = errors.New("模型配置已改变，请重新选择")

// deliveryPlan 是给一份需求选好的交付方式。t 为空时原样交付。
type deliveryPlan struct {
	input *liveStream
	t     *translator
}

// plan 在 h.mu 内核对来源和需求。需求限定了语种时，没有语种信息的来源不算数。
func (sub *subscription) plan(input *liveStream, t *translator) (deliveryPlan, error) {
	p := deliveryPlan{input: input}
	rate := input.Rate
	if !sub.satisfiedBy(input) {
		if t == nil || input.Kind != plugin.KindName(routing.Voice) || t.outputKind() != sub.port.Kind {
			return p, errors.New("所选来源不是插件要的内容类型或语种")
		}
		if t.inputRate != rate {
			return p, fmt.Errorf("模型 %s 需要 %d Hz 的声音，来源是 %d Hz", t.key.model, t.inputRate, rate)
		}
		p.t, rate = t, t.voiceRate
	}
	if sub.rate != 0 && sub.rate != rate {
		return p, fmt.Errorf("插件需要 %d Hz 的声音，实际是 %d Hz", sub.rate, rate)
	}
	return p, nil
}

func (sub *subscription) satisfiedBy(s *liveStream) bool {
	return s.Kind == sub.port.Kind && (sub.language == "" || sub.language == s.Language)
}

// localResult 是一份需求正在用的结果。直接用现成的流时 output 为空，不维持采集或付费。
type localResult struct {
	input, stream *liveStream
	output        *translated
}

// start 取得一份使用权，需要时开始翻译。打开模型在锁外进行，见 ready。
func (h *pluginHost) startDelivery(p deliveryPlan) (*localResult, error) {
	if p.t == nil {
		return &localResult{input: p.input, stream: p.input}, nil
	}
	if !p.t.valid() {
		return nil, errModelChanged
	}
	var out *translated
	for _, call := range p.input.translations {
		if call.key == p.t.key {
			if out = call.output(p.t.outputKind()); out != nil {
				break
			}
		}
	}
	if out == nil {
		out = h.startTranslation(p.input, p.t).output(p.t.outputKind())
	}
	out.call.users++
	out.users++
	h.expose(out.stream)
	return &localResult{input: p.input, stream: out.stream, output: out}, nil
}

func (h *pluginHost) startTranslation(input *liveStream, t *translator) *translation {
	ctx, stop := context.WithCancelCause(h.ctx)
	call := &translation{input: input, key: t.key, ctx: ctx, stop: stop,
		frames: make(chan contract.Frame, 100), ready: make(chan struct{}), done: make(chan struct{})}
	add := func(kind routing.Content, name string, rate int) {
		o := &translated{call: call}
		o.stream = h.newStream(StreamInfo{Name: input.Name + " · " + name, Kind: plugin.KindName(kind), Language: t.key.language,
			Rate: rate, Session: input.Session, Source: input.Source, Received: input.Received}, input.source)
		o.stream.producer = o
		call.outputs = append(call.outputs, o)
	}
	add(routing.Captions, "译文", 0)
	if t.voiceRate != 0 {
		add(routing.Voice, "译音", t.voiceRate)
	}
	input.translations = append(input.translations, call)
	h.workers.Go(func() { h.runTranslation(call, t) })
	held := input.held
	input.hold, input.held = false, nil
	for _, f := range held {
		h.publish(input, f)
	}
	return call
}

func (h *pluginHost) runTranslation(call *translation, t *translator) {
	run, err := t.open(call.ctx, call.frames, func(f contract.Frame) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if call.ctx.Err() != nil {
			return context.Cause(call.ctx)
		}
		for _, o := range call.outputs {
			if matchesStream(o.stream.Kind, f) {
				call.input.observe(o, f)
				h.publish(o.stream, f)
				return nil
			}
		}
		return errors.New("模型返回了没有要求的内容类型")
	})
	call.openErr = err
	close(call.ready)
	if err == nil {
		err = run()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if call.ctx.Err() != nil {
		err = context.Cause(call.ctx)
	}
	h.endTranslation(call, err)
	close(call.done)
}

func (h *pluginHost) endTranslation(call *translation, cause error) {
	in := call.input
	for i, c := range in.translations {
		if c == call {
			in.translations = append(in.translations[:i:i], in.translations[i+1:]...)
			call.stop(cause)
			for _, o := range call.outputs {
				h.endStream(o.stream, cause)
			}
			return
		}
	}
}

func (r *localResult) ready() error {
	if r.output == nil {
		return nil
	}
	<-r.output.call.ready
	return r.output.call.openErr
}

// release 在 h.mu 内归还使用权。插件退出、来源关闭都可能在翻译自己的协程里触发，
// 所以不在锁内等它结束，返回的 done 供锁外等待，没有停掉调用时为空。
func (h *pluginHost) release(r *localResult) (done <-chan struct{}) {
	if r.output == nil {
		return nil
	}
	call := r.output.call
	if r.output.users--; r.output.users == 0 {
		h.conceal(r.stream)
	}
	if call.users--; call.users > 0 {
		return nil
	}
	h.endTranslation(call, context.Canceled)
	return call.done
}

func matchesStream(kind string, f contract.Frame) bool {
	switch kind {
	case "captions":
		if f.Kind == contract.KindText && f.Codec == contract.CodecCaption {
			_, err := plugin.Frame(kind, f.Data)
			return err == nil
		}
	case "voice":
		return f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16 && len(f.Data) > 0 && len(f.Data) <= 1<<20 && len(f.Data)%2 == 0
	}
	return false
}
