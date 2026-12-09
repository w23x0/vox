package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// Lent：这次是替别的机器调（节点入口填）。只用本机自己的模型，不再经任何机器转：
	// 路由只由发起的那台选，见 Tenant.Lendable。
	Lent bool
}

// Session 是一次交互。生命周期：Open → (Subscribe…) → Start → 结束（Done 关闭）。
//
// 先 Subscribe 再 Start，是为了保证订阅者不会错过模型的第一帧输出。
type Session struct {
	t      *Tenant
	info   SessionInfo
	model  contract.Model
	spec   *contract.Spec
	prep   contract.Prepared // 准备好的模型（远端节点的会话等）；会话结束时关闭
	stat   string            // 记延迟统计用的 profile 名（路线时是候选）
	param  json.RawMessage
	thread string

	ctx    context.Context
	cancel context.CancelFunc

	// 输入按 Kind 分两条队列：音频走 Realtime（模型跟不上就丢旧帧），
	// 文本/控制走 Reliable（打断信号一个都不能丢），再由 pump 合并成模型看到的一个 In。
	audioIn *queue.Queue
	otherIn *queue.Queue
	out     *hub.Hub

	started    atomic.Bool
	finishOnce sync.Once
	done       chan struct{}
	err        error // done 关闭后只读

	outSeq   [contract.KindControl + 1]atomic.Uint64 // 输出序号，按 Kind 各自计数
	firstOut atomic.Int64                            // 首帧延迟（纳秒），0 = 还没有输出
	firstIn  atomic.Int64                            // 第一帧输入相对 Started 的时间（纳秒），0 = 还没有
	startAt  time.Time                               // Start 的时刻；Start 之前写、模型协程里读（go 语句保证先后）
	ready    atomic.Int64                            // Start → 第一个 CtlReady（纳秒），0 = 还没有；见 record
	framesIn atomic.Uint64
	framesOu atomic.Uint64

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
	if _, ok := ps.models[o.Profile]; !ok {
		if _, ok := ps.routes[o.Profile]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, o.Profile)
		}
	}
	if o.Mode < contract.Unary || o.Mode > contract.Duplex {
		return nil, fmt.Errorf("engine: invalid mode %d", o.Mode)
	}
	// 第一版没有任何组件产生句柄，所以任何句柄都必然"找不到"。在这里统一拦下，
	// 而不是让每个 driver 各自判断——否则不认识 Thread 的 driver（比如 echo）
	// 会把"只有新增消息"的输入当成完整历史，悄悄答错。
	// 等某个 driver 或中继真的开始产生句柄，这个检查改成"问模型认不认这个句柄"。
	if o.Thread != "" {
		return nil, contract.ErrThreadNotFound
	}
	if err := t.ctx.Err(); err != nil {
		return nil, fmt.Errorf("engine: tenant %q is closed", t.id)
	}

	// 选路、准备在会话登记之前：准备可能要连远端，失败了直接换候选或报错，
	// 不让一个半成品会话出现在会话表和钩子里。
	used, bm, prep, _, err := t.pick(ctx, ps, o.Profile, o)
	if err != nil {
		return nil, err
	}
	var via string
	if used != o.Profile {
		via = used
	}
	return t.newSession(ctx, ps, o, bm, prep, used, via)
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
// 模型能准备（contract.Preparer）就先准备，准备的时间不算进延迟。
func (t *Tenant) OpenModel(ctx context.Context, m AdHocModel, o OpenOptions) (*Session, error) {
	if m.Model == nil {
		return nil, errors.New("engine: OpenModel without a model")
	}
	if o.Mode < contract.Unary || o.Mode > contract.Duplex {
		return nil, fmt.Errorf("engine: invalid mode %d", o.Mode)
	}
	if o.Thread != "" {
		return nil, contract.ErrThreadNotFound // 理由同 Open
	}
	if err := t.ctx.Err(); err != nil {
		return nil, fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	o.Profile = m.Name
	bm := boundModel{driver: m.Driver, model: m.Model}
	var prep contract.Prepared
	if pr, ok := m.Model.(contract.Preparer); ok {
		pctx, cancel := context.WithTimeout(ctx, PrepareTimeout)
		p, err := pr.Prepare(pctx, contract.PrepareOptions{Mode: o.Mode, Params: o.Params})
		cancel()
		if err != nil {
			return nil, err
		}
		prep = p
	}
	// used 为空：临时模型不进按 profile 名的选路统计（名字不是 profile，记了也没人查）。
	return t.newSession(ctx, t.profiles(), o, bm, prep, "", "")
}

// newSession 用选定（并已准备好）的模型建会话、登记进租户。used 是选路统计用的 profile 名，空 = 不记。
func (t *Tenant) newSession(ctx context.Context, ps *profileSet, o OpenOptions, bm boundModel, prep contract.Prepared, used, via string) (*Session, error) {
	model, spec := bm.model, specOf(bm.model)
	if prep != nil {
		model = prep
		if ps := specOf(prep); ps != nil {
			spec = ps
		}
	}
	route := ps.routeOf(bm.model, prep)
	var upstream string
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

	s := &Session{
		t:      t,
		model:  model,
		spec:   spec,
		prep:   prep,
		stat:   used,
		param:  o.Params,
		thread: o.Thread,
		info: SessionInfo{
			Tenant: t.id, ID: newID(), Profile: o.Profile, Driver: bm.driver,
			Mode: o.Mode, Upstream: upstream, Started: time.Now(),
			Caller: o.Caller, Via: via, Node: route.Node, Security: route.Security,
		},
		ctx: sctx,
		cancel: func() {
			stopGraft()
			cancelT()
			cancelBase()
		},
		audioIn: queue.New(queue.Realtime, audioInSize),
		otherIn: queue.New(queue.Reliable, otherInSize),
		out:     hub.New(),
		done:    make(chan struct{}),
	}

	t.mu.Lock()
	if err := t.ctx.Err(); err != nil { // 租户/引擎已关停，不再接新会话
		t.mu.Unlock()
		s.cancel()
		s.closePrep()
		return nil, fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	if t.max > 0 && len(t.sessions) >= t.max {
		t.mu.Unlock()
		s.cancel()
		s.closePrep()
		return nil, ErrTooManySessions
	}
	t.sessions[s.info.ID] = s
	t.e.sessions.Add(1)
	t.mu.Unlock()

	// 兜底：如果调用方拿到会话后既没 Start 也没 Cancel 就走了，ctx 取消时这里负责回收，
	// 保证会话不会永远挂在租户表里。
	context.AfterFunc(sctx, func() {
		if s.started.CompareAndSwap(false, true) {
			s.finish(sctx.Err())
		}
	})
	s.t.e.hooks.SessionStart(s.info)
	return s, nil
}

// ID 返回会话 ID。
func (s *Session) ID() string { return s.info.ID }

// Info 返回会话描述。
func (s *Session) Info() SessionInfo { return s.info }

// Spec 返回会话所用模型的能力声明；模型未声明时 ok 为 false。
func (s *Session) Spec() (spec contract.Spec, ok bool) {
	if s.spec != nil {
		return *s.spec, true
	}
	return contract.Spec{}, false
}

func (s *Session) closePrep() {
	if s.prep != nil {
		s.prep.Close()
	}
}

// Context 返回会话 ctx（会话结束后被取消）。
func (s *Session) Context() context.Context { return s.ctx }

// Subscribe 订阅会话输出，见 hub.Hub.Subscribe。
func (s *Session) Subscribe(p queue.Policy, size int, kinds ...contract.Kind) *hub.Subscription {
	return s.out.Subscribe(p, size, kinds...)
}

// Send 送入一帧输入。音频不会阻塞（满了丢旧）；文本/控制在模型跟不上时阻塞（背压）。
func (s *Session) Send(ctx context.Context, f contract.Frame) error {
	s.framesIn.Add(1)
	if s.firstIn.Load() == 0 {
		s.firstIn.CompareAndSwap(0, int64(max(time.Since(s.info.Started), 1)))
	}
	if f.Kind == contract.KindAudio {
		return s.audioIn.Put(ctx, f)
	}
	return s.otherIn.Put(ctx, f)
}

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

		s.t.mu.Lock()
		delete(s.t.sessions, s.info.ID)
		s.t.mu.Unlock()
		s.closePrep()
		s.record(err)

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

// record 把这次会话记进选路统计。延迟取「第一帧输入 → 第一帧输出」：这才是这条路线本身的快慢；
// 从 Started 算会把调用方迟迟不说话的时间也算进来。准备（连远端）的时间不算——Duplex 里
// 调用方是在 Open 返回之后才开始说话的，准备时间不落在它感受到的延迟上。
// 没出一帧就出错算这条路失败；被调用方取消、或没输入就结束的不算数。
//
// 本机直连厂商的会话（Node 为空、声明了上游模型）另外按上游模型记一份「连上厂商要多久」（见 Tenant.UpstreamLatency）：
// 口径是 Start → 模型发出第一个 CtlReady（实时模型握手完成、会话配置被厂商确认）。只看握手不看首字，
// 是因为节点之间比较谁去调更快时要的是「这台机器到这家厂商」的线路快慢，模型自己出字的时间两边一样；
// 而且这样测速探测（开会话等就绪就关，见 gateway/peergw）和真实调用是同一个口径，真实调用能顺手更新。
// 不发 CtlReady 的模型（非实时）不记；没就绪就出错（非取消）记一次失败。
func (s *Session) record(err error) {
	in, out := time.Duration(s.firstIn.Load()), time.Duration(s.firstOut.Load())
	now := time.Now()
	if s.stat != "" {
		switch {
		case out > 0 && in > 0 && out >= in:
			s.t.stats.sample(s.stat, out-in, now)
		case out > 0 && in == 0:
			s.t.stats.sample(s.stat, out, now) // 不需要输入的模型（有，但少）
		case out == 0 && err != nil && !errors.Is(err, context.Canceled):
			s.t.stats.fail(s.stat, now)
		}
	}
	if s.info.Node == "" && s.info.Upstream != "" {
		switch ready := time.Duration(s.ready.Load()); {
		case ready > 0:
			s.t.upstreams.sample(s.info.Upstream, ready, now)
		case err != nil && !errors.Is(err, context.Canceled):
			s.t.upstreams.fail(s.info.Upstream, now)
		}
	}
}

// output 是交给模型的 Sink：统一编号、补时间戳、记首帧延迟，然后交给 hub 扇出。
// 用"同一块内存的另一个类型"实现，避免 Session 自己暴露 Put 方法被网关误用。
type output Session

func (o *output) Put(ctx context.Context, f contract.Frame) error {
	s := (*Session)(o)
	f = s.stamp(f)
	elapsed := time.Since(s.info.Started)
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
