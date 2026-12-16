package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// 输入队列容量。音频按 20ms 一帧算，50 帧 ≈ 1 秒——再多积压就该丢旧的了。
const (
	audioInSize = 50
	otherInSize = 64
)

// OpenOptions 是打开会话的参数。
type OpenOptions struct {
	Profile string
	Mode    contract.Mode
	Params  json.RawMessage
	Timeout time.Duration // 0 = 不设整体超时（Duplex 通常不设）
	// Thread 是续接句柄，原样交给 Call.Thread（语义见那里）。
	Thread string
	// Caller 原样记进 SessionInfo.Caller。
	Caller string
	// ReliableAudio 在模型跟不上时反压输入，不丢旧帧。使用方须并发读取输出，
	// 否则两头的队列都满时可能互相等待。缺省仍按实时采集丢旧。
	ReliableAudio bool
}

// Session 是一次交互。生命周期：Open → (Subscribe…) → Start → 结束（Done 关闭）。
//
// 先 Subscribe 再 Start，是为了保证订阅者不会错过模型的第一帧输出。
type Session struct {
	t         *Tenant
	info      SessionInfo
	model     contract.Model
	spec      *contract.Spec
	stat      *CandidateStats // 跟随选定的模型（路线时是候选），不在结束时按名称查找
	upstreams map[string]CandidateStats
	param     json.RawMessage
	thread    string

	ctx    context.Context
	cancel context.CancelFunc

	// 输入按 Kind 分两条队列：音频默认走 Realtime（模型跟不上就丢旧帧），
	// 文本/控制走 Reliable（打断信号一个都不能丢），再由 pump 合并成模型看到的一个 In。
	audioIn *queue.Queue
	otherIn *queue.Queue
	out     *hub.Hub

	started    atomic.Bool
	finishOnce sync.Once
	done       chan struct{}
	err        error // done 关闭后只读

	outSeq      [contract.KindControl + 1]atomic.Uint64 // 输出序号，按 Kind 各自计数
	firstOut    atomic.Int64                            // 首帧延迟（纳秒），0 = 还没有输出
	firstIn     atomic.Int64                            // 第一帧输入内容相对 Started 的时间（纳秒）
	firstResult atomic.Int64                            // 第一帧输出内容，选路用，忽略就绪等控制帧
	startAt     time.Time                               // Start 的时刻；Start 之前写、模型协程里读（go 语句保证先后）
	ready       atomic.Int64                            // Start → 第一个 CtlReady（纳秒），0 = 还没有；见 record
	framesIn    atomic.Uint64
	framesOu    atomic.Uint64

	// 本会话累计用量。钩子是给计费/指标的全局观测点，而网关有时需要把用量回给
	// 这次调用的发起者（比如 OpenAI 兼容响应里的 usage），所以会话自己也记一份。
	usageMu  sync.Mutex
	usage    contract.Usage
	usageSet bool // driver 是否上报过；没上报和"用了 0 个"要区分开
}

// Open 创建会话但不启动。ctx 是调用方（通常是网关连接）的生命周期：
// 它被取消，会话就被取消；租户被关闭，会话也被取消。
func (t *Tenant) Open(ctx context.Context, o OpenOptions) (*Session, error) {
	// 整个 Open 只用这一份 profile：期间有人 Replace 也不会前后不一致。会话打开后一直用这里选定的模型，
	// 不受之后的 Replace 影响。
	ps := t.profiles()
	bm := ps.models[o.Profile]
	rc, isRoute := ps.routes[o.Profile]
	if bm == nil && !isRoute {
		return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, o.Profile)
	}
	if err := t.validateOpen(o); err != nil {
		return nil, err
	}
	// 选路在会话登记之前：选不出来直接报错，不让一个半成品会话出现在会话表和钩子里。
	if isRoute {
		var err error
		bm, err = t.pick(ps, o.Profile, rc)
		if err != nil {
			return nil, err
		}
	}
	return t.newSession(ctx, o, bm, 0)
}

func (t *Tenant) validateOpen(o OpenOptions) error {
	if o.Mode < contract.Unary || o.Mode > contract.Duplex {
		return fmt.Errorf("engine: invalid mode %d", o.Mode)
	}
	// 第一版没有任何组件产生句柄，所以任何句柄都必然"找不到"。在这里统一拦下，
	// 而不是让每个 driver 各自判断——否则不认识 Thread 的 driver（比如 echo）
	// 会把"只有新增消息"的输入当成完整历史，悄悄答错。
	// 等某个 driver 或服务器上的节点真的开始产生句柄，这个检查改成"问模型认不认这个句柄"。
	if o.Thread != "" {
		return contract.ErrThreadNotFound
	}
	if err := t.ctx.Err(); err != nil {
		return fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	return nil
}

// AdHocModel 是不在 profile 表里、由调用方临时交来的模型（比如拿别的机器给的短期令牌打开的模型、
// 转发别的机器字幕的模型）。它照样走会话、钩子、计费和延迟统计，只是不进按 profile 名的选路统计。
type AdHocModel struct {
	// Name 记进 SessionInfo.Profile，给人看（比如 "peer/<对方机器 ID>"），不必是 profile 名。
	Name   string
	Driver string // 记进 SessionInfo.Driver
	Model  contract.Model
}

// OpenModel 用一个临时模型开会话，其余和 Open 一样（o.Profile 被忽略，Name 代替它）。
func (t *Tenant) OpenModel(ctx context.Context, m AdHocModel, o OpenOptions) (*Session, error) {
	if m.Model == nil {
		return nil, errors.New("engine: OpenModel without a model")
	}
	if err := t.validateOpen(o); err != nil {
		return nil, err
	}
	o.Profile = m.Name
	bm := &boundModel{name: m.Name, driver: m.Driver, model: m.Model, upstreams: t.profiles().upstreams}
	return t.newSession(ctx, o, bm, 0)
}

// newSession 用选定的模型建会话、登记进租户。只有 ProfileBinding 要求登记时仍是绑定的版本。
func (t *Tenant) newSession(ctx context.Context, o OpenOptions, bm *boundModel, requiredGeneration uint64) (*Session, error) {
	model, spec := bm.model, specOf(bm.model)
	var upstream, via string
	if bm.name != o.Profile {
		via = bm.name
	}
	if spec != nil {
		upstream = spec.Upstream
	}

	// 会话 ctx 有两个"父亲"：调用方 ctx 和租户 ctx。context 只能有一个父节点，
	// 所以以调用方为父，再用 AfterFunc 把租户的取消"嫁接"过来。
	base, cancelBase := context.WithCancel(ctx)
	sctx, cancelT := base, context.CancelFunc(func() {})
	if o.Timeout > 0 {
		sctx, cancelT = context.WithTimeout(base, o.Timeout)
	}
	stopGraft := context.AfterFunc(t.ctx, cancelBase)

	audioPolicy := queue.Realtime
	if o.ReliableAudio {
		audioPolicy = queue.Reliable
	}
	s := &Session{
		t:     t,
		model: model,
		spec:  spec,
		stat:  bm.stat, upstreams: bm.upstreams,
		param:  slices.Clone(o.Params),
		thread: o.Thread,
		info: SessionInfo{
			Tenant: t.id, ID: newID(), Profile: o.Profile, Driver: bm.driver,
			Mode: o.Mode, Upstream: upstream, Started: time.Now(),
			Caller: o.Caller, Via: via,
		},
		ctx: sctx,
		cancel: func() {
			stopGraft()
			cancelT()
			cancelBase()
		},
		audioIn: queue.New(audioPolicy, audioInSize),
		otherIn: queue.New(queue.Reliable, otherInSize),
		out:     hub.New(),
		done:    make(chan struct{}),
	}

	if err := t.register(s, requiredGeneration); err != nil {
		s.cancel()
		return nil, err
	}

	s.t.e.hooks.SessionStart(s.info)
	// 兜底：如果调用方拿到会话后既没 Start 也没 Cancel 就走了，ctx 取消时这里负责回收，
	// 保证会话不会永远挂在租户表里。
	context.AfterFunc(sctx, func() {
		if s.started.CompareAndSwap(false, true) {
			s.finish(sctx.Err())
		}
	})
	return s, nil
}

// register 把关闭检查、版本校验、登记和计数放在一起。锁内不调用 driver 或宿主钩子。
func (t *Tenant) register(s *Session, requiredGeneration uint64) error {
	t.e.mu.RLock()
	defer t.e.mu.RUnlock()
	if t.ctx.Err() != nil {
		return fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if requiredGeneration != 0 && t.profiles().generation != requiredGeneration {
		return ErrUnknownProfile
	}
	if t.max > 0 && len(t.sessions) >= t.max {
		return ErrTooManySessions
	}
	t.sessions[s.info.ID] = s
	t.e.sessions.Add(1)
	return nil
}

// ID 返回会话 ID。
func (s *Session) ID() string { return s.info.ID }

// Info 返回会话描述。
func (s *Session) Info() SessionInfo { return s.info }

// Spec 返回会话所用模型的独立能力快照；模型未声明时 ok 为 false。
func (s *Session) Spec() (spec contract.Spec, ok bool) {
	if s.spec != nil {
		return s.spec.Clone(), true
	}
	return contract.Spec{}, false
}

// Context 返回会话 ctx（会话结束后被取消）。
func (s *Session) Context() context.Context { return s.ctx }

// Subscribe 订阅会话输出，见 hub.Hub.Subscribe。
func (s *Session) Subscribe(p queue.Policy, size int, kinds ...contract.Kind) *hub.Subscription {
	return s.out.Subscribe(p, size, kinds...)
}

// Send 送入一帧输入。音频默认不阻塞（满了丢旧，ReliableAudio 时等待）；文本/控制在模型跟不上时阻塞（背压）。
func (s *Session) Send(ctx context.Context, f contract.Frame) error {
	s.framesIn.Add(1)
	if s.firstIn.Load() == 0 && hasContent(f) {
		s.firstIn.CompareAndSwap(0, int64(max(time.Since(s.info.Started), 1)))
	}
	if f.Kind == contract.KindAudio {
		return s.audioIn.Put(ctx, f)
	}
	return s.otherIn.Put(ctx, f)
}

// InputDropped 返回到目前为止丢掉的输入音频帧数（模型跟不上、音频队列满了丢旧）。
// 整段提交录音的调用方据此确认一帧都没丢，见 transcribe 包。
func (s *Session) InputDropped() uint64 { return s.audioIn.Dropped() }

// CloseInput 声明输入结束。模型会看到 In 被关闭。
func (s *Session) CloseInput() {
	s.audioIn.Close()
	s.otherIn.Close()
}

// Cancel 取消会话（幂等）。
func (s *Session) Cancel() {
	s.cancel()
	if s.started.CompareAndSwap(false, true) { // 还没启动：直接收尾
		s.finish(context.Canceled)
	}
}

// Done 在会话彻底结束（输出已关闭、已从租户移除）后关闭。
func (s *Session) Done() <-chan struct{} { return s.done }

// Err 返回会话结束原因；Done 关闭前调用结果无意义。
func (s *Session) Err() error { return s.err }

// Usage 返回本会话累计的用量；driver 从没上报过时 ok 为 false。
// Done 关闭后读到的才是最终值。
func (s *Session) Usage() (u contract.Usage, ok bool) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	return s.usage, s.usageSet
}

// Start 启动模型。只有第一次调用有效。
func (s *Session) Start() {
	if !s.started.CompareAndSwap(false, true) {
		return
	}
	s.startAt = time.Now()
	in := make(chan contract.Frame)
	go s.pump(in)
	go func() {
		err := s.model.Run(s.ctx, contract.Call{
			Mode:   s.info.Mode,
			Params: s.param,
			Thread: s.thread,
			In:     in,
			Out:    (*output)(s),
			Report: func(u contract.Usage) {
				s.usageMu.Lock()
				s.usage = s.usage.Add(u)
				s.usageSet = true
				s.usageMu.Unlock()
				s.t.e.hooks.Usage(s.info, u)
			},
		})
		s.finish(err)
	}()
}

// pump 把两条输入队列合并成模型看到的一个 In channel。
// 它是 in 的唯一发送者，所以也由它负责关闭 in（Go 的规矩：谁发送谁关闭）。
func (s *Session) pump(in chan<- contract.Frame) {
	defer close(in)
	audio, other := s.audioIn.C(), s.otherIn.C()
	for audio != nil || other != nil {
		var f contract.Frame
		var ok bool
		// 先非阻塞地看一眼文本/控制：打断信号不应排在一堆音频后面。
		select {
		case f, ok = <-other:
			if !ok {
				other = nil // nil channel 在 select 里永远不就绪，相当于把这一路摘掉
				continue
			}
		default:
			select {
			case f, ok = <-other:
				if !ok {
					other = nil
					continue
				}
			case f, ok = <-audio:
				if !ok {
					audio = nil
					continue
				}
			case <-s.ctx.Done():
				return
			}
		}
		select {
		case in <- f:
		case <-s.ctx.Done():
			return
		}
	}
}

// finish 收尾（只执行一次）：取消 ctx、关闭输入、广播错误、关闭输出、移出租户、调钩子。
func (s *Session) finish(err error) {
	s.finishOnce.Do(func() {
		s.cancel()
		s.CloseInput()
		if err != nil {
			// 走 stamp 统一编号：直接 Put 会让错误帧 seq 停在 0（未编号），接收方没法据此判断丢帧。
			// 不走 output.Put，是因为错误不该算"首帧输出"，也不该计入模型输出帧数。
			_ = s.out.Put(context.Background(), s.stamp(contract.Control(contract.CtlError, []byte(err.Error()))))
		}
		s.out.Close()

		// errors.Is 可能调用 driver 自定义的错误方法，放在租户锁外。
		failed := err != nil && !errors.Is(err, context.Canceled)
		s.t.mu.Lock()
		delete(s.t.sessions, s.info.ID)
		s.record(failed)
		s.t.mu.Unlock()

		s.err = err
		// 走到这里时 Run 已经返回（或从没启动），不会再有 Report，读到的就是最终用量。
		usage, reported := s.Usage()
		s.t.e.hooks.SessionEnd(s.info, Stats{
			Duration:      time.Since(s.info.Started),
			FirstOutput:   time.Duration(s.firstOut.Load()),
			FramesIn:      s.framesIn.Load(),
			FramesOut:     s.framesOu.Load(),
			InDropped:     s.audioIn.Dropped(),
			Usage:         usage,
			UsageReported: reported,
			Cost:          s.t.e.cost(s.info.Upstream, usage, reported),
		}, err)
		close(s.done) // close 建立 happens-before：Done 之后读 s.err 是安全的
		s.t.e.sessions.Done()
	})
}

// hasContent 只检查帧类型和载荷长度，具体内容由 driver 解释。
func hasContent(f contract.Frame) bool {
	return f.Kind != contract.KindControl && len(f.Data) != 0
}

// record 在 Tenant.mu 下按首次输入内容到首次输出内容的耗时选路。就绪可能早于用户说话，
// 也可能晚于第一帧输入。仅握手后取消不采样，出结果前报错记一次失败。
//
// 本机直连厂商的会话（Node 为空、声明了上游模型）另外按上游模型记一份「连上厂商要多久」（见 Tenant.UpstreamLatency）：
// 从 Start 量到第一个 CtlReady，只代表建立连接和确认会话配置的时间。
// 首次可读内容另行计时，避免把握手当作出字延迟或重复相加。
// 不发 CtlReady 的模型（非实时）不记；没就绪就出错（非取消）记一次失败。
func (s *Session) record(failed bool) {
	in, out := time.Duration(s.firstIn.Load()), time.Duration(s.firstResult.Load())
	now := time.Now()
	if s.stat != nil {
		switch {
		case out > 0 && in > 0 && out >= in:
			s.stat.sample(out-in, now)
		case out > 0 && in == 0:
			s.stat.sample(out, now) // 不需要输入的模型（有，但少）
		case out == 0 && failed:
			s.stat.fail(now)
		}
	}
	ready := time.Duration(s.ready.Load())
	if s.info.Upstream != "" && (ready > 0 || failed) {
		st := s.upstreams[s.info.Upstream]
		if ready > 0 {
			st.sample(ready, now)
		} else {
			st.fail(now)
		}
		s.upstreams[s.info.Upstream] = st
	}
}

// output 是交给模型的 Sink：统一编号、补时间戳、记首帧延迟，然后交给 hub 扇出。
// 用"同一块内存的另一个类型"实现，避免 Session 自己暴露 Put 方法被网关误用。
type output Session

func (o *output) Put(ctx context.Context, f contract.Frame) error {
	s := (*Session)(o)
	f = s.stamp(f)
	elapsed := max(time.Since(s.info.Started), 1)
	if s.firstResult.Load() == 0 && hasContent(f) {
		s.firstResult.CompareAndSwap(0, int64(elapsed))
	}
	if s.firstOut.CompareAndSwap(0, int64(elapsed)) {
		s.t.e.hooks.FirstOutput(s.info, elapsed)
	}
	if s.ready.Load() == 0 && f.IsControl(contract.CtlReady) {
		s.ready.CompareAndSwap(0, int64(max(time.Since(s.startAt), 1)))
	}
	s.framesOu.Add(1)
	return s.out.Put(ctx, f)
}

// stamp 给一帧输出编号并补时间戳。会话发出的每一帧（模型输出、内核的错误帧）都必须经过这里，
// 序号空间才是连续的。
func (s *Session) stamp(f contract.Frame) contract.Frame {
	if int(f.Kind) < len(s.outSeq) {
		f.Seq = s.outSeq[f.Kind].Add(1) // 从 1 开始：0 留给"未编号"，漏编号的帧一眼可见
	}
	if f.TS == 0 {
		f.TS = time.Since(s.info.Started).Microseconds()
	}
	return f
}
