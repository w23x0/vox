package desktop

import (
	"context"
	"errors"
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
	model   routing.Model
	name    string // 结果的显示名
	rate    int    // 声音结果的采样率
	variant string // 影响结果的其他参数，例如是否同时生成译音
	config  *built // 同名模型重新配置后不能沿用旧调用
	open    func(context.Context, <-chan contract.Frame, func(contract.Frame) error) (localRun, error)
}

type localRun func() error

// 处理表属于这一次打开的流。即使两个插件声称相同的来源、轨道、会话也不合并。
type processKey struct {
	model   string
	payment routing.Payment
	want    routing.Info
	rate    int
	variant string
	config  *built
}

type localProcess struct {
	key           processKey
	input, output *liveStream
	users         int
	ctx           context.Context
	stop          context.CancelCauseFunc
	frames        chan contract.Frame
	ready, done   chan struct{}
	openErr       error // ready 关闭后读取
}

// 一份需求拥有其路径上每次处理的一份使用权。直接绑定现成流时路径为空，
// 读取结果的授权不包含维持采集或继续付费的授权。
type localResult struct {
	id            uint64
	host          *pluginHost
	stream        *liveStream
	steps         []*localProcess
	exposed       bool
	releaseSource func()
	once          sync.Once
}

func (s *liveStream) info() routing.Info {
	return routing.Info{Kind: plugin.Kind(s.Kind), Language: s.Language}
}

func streamKind(k routing.Content) string {
	switch k {
	case routing.Text:
		return "text"
	case routing.Captions:
		return "captions"
	case routing.Image:
		return "image"
	case routing.Voice:
		return "voice"
	}
	return ""
}

// resolve 在 h.mu 内选路并预留处理。实际接收点是本机，向哪个端口或视图
// 交付是另外的逐项授权。这里既不搜索其他插件的流，也不推断任何传输通道。
func (h *pluginHost) resolve(input *liveStream, want routing.Info, allowed ...localTransform) (*localResult, error) {
	if h.closed || input == nil || input.closed {
		return nil, errors.New("这一路内容已结束")
	}
	in := routing.Input{ID: strconv.FormatUint(input.ID, 10), At: localNode, Source: input.source, Info: input.info()}
	net := routing.Network{Inputs: []routing.Input{in}}
	byModel := make(map[routing.Model]localTransform, len(allowed))
	for _, t := range allowed {
		m := t.model
		if m.At != localNode || m.Via != "" || m.Payment != routing.Own || t.open == nil ||
			streamKind(m.Output.Kind) == "" || !plugin.Language(m.Output.Language) ||
			(m.Output.Kind == routing.Voice && (t.rate < 8000 || t.rate > 192000)) || (m.Output.Kind != routing.Voice && t.rate != 0) {
			return nil, errors.New("本机转换的地点、额度、输出格式或实现无效")
		}
		net.Models = append(net.Models, m)
		byModel[m] = t
	}
	decision, err := net.Plan(routing.Demand{Source: in.Source, Receiver: localNode, Want: want}, nil)
	if err != nil {
		return nil, err
	}
	result := &localResult{id: h.number(), host: h, stream: input}
	var previous *localProcess
	for _, step := range decision.Paths[decision.Index].Steps {
		// Network 没有通道，所有步骤均来自上面的明确声明。
		t := byModel[step.(routing.Model)]
		s := result.stream
		key := processKey{t.model.Name, t.model.Payment, t.model.Output, t.rate, t.variant, t.config}
		p := s.processing[key]
		if p == nil {
			ctx, stop := context.WithCancelCause(h.ctx)
			out := h.newStream(StreamInfo{Name: s.Name + " · " + t.name, Kind: streamKind(key.want.Kind),
				Language: key.want.Language, Rate: key.rate, Session: s.Session, Source: s.Source, Received: s.Received}, s.source)
			p = &localProcess{key: key, input: s, output: out, ctx: ctx, stop: stop,
				frames: make(chan contract.Frame, 100), ready: make(chan struct{}), done: make(chan struct{})}
			s.processing[key] = p
			upstream := previous
			h.workers.Go(func() { h.runProcess(p, upstream, t) })
		}
		p.users++
		result.steps = append(result.steps, p)
		result.stream = p.output
		previous = p
	}
	return result, nil
}

// start 等候资源打开。只有明确请求的最终结果进入可供手动绑定的流列表。
func (r *localResult) start() error {
	for _, p := range r.steps {
		<-p.ready
		if p.openErr != nil {
			r.release()
			return p.openErr
		}
	}
	h := r.host
	h.mu.Lock()
	if h.closed || r.stream.closed {
		h.mu.Unlock()
		r.release()
		return errors.New("本机处理已结束")
	}
	if len(r.steps) != 0 {
		h.expose(r.stream)
		r.stream.exposures++
		r.exposed = true
	}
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

// release 在宿主锁外调用。最后一个使用者等到设备和模型都已释放再返回。
func (r *localResult) release() {
	r.once.Do(func() {
		h := r.host
		var wait []*localProcess
		h.mu.Lock()
		if r.exposed {
			r.stream.exposures--
			if r.stream.exposures == 0 {
				h.conceal(r.stream)
			}
		}
		for i := len(r.steps) - 1; i >= 0; i-- {
			p := r.steps[i]
			p.users--
			if p.users == 0 {
				h.endProcess(p, context.Canceled)
				wait = append(wait, p)
			}
		}
		h.mu.Unlock()
		for _, p := range wait {
			<-p.done
		}
		if r.releaseSource != nil {
			r.releaseSource()
		}
	})
}

func (h *pluginHost) endProcess(p *localProcess, cause error) {
	if p.input.processing[p.key] != p {
		return
	}
	delete(p.input.processing, p.key)
	p.stop(cause)
	h.endStream(p.output, cause)
}

func (h *pluginHost) runProcess(p, upstream *localProcess, t localTransform) {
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
			if !matchesStream(p.output.Kind, f) {
				return errors.New("本机处理返回了未获准的内容类型")
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if p.ctx.Err() != nil {
				return context.Cause(p.ctx)
			}
			h.publish(p.output, f)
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
