package engine

import (
	"context"
	"encoding/json"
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
}

// Session 是一次交互。生命周期：Open → (Subscribe…) → Start → 结束（Done 关闭）。
//
// 先 Subscribe 再 Start，是为了保证订阅者不会错过模型的第一帧输出。
type Session struct {
	t     *Tenant
	info  SessionInfo
	model contract.Model
	param json.RawMessage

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
	framesIn atomic.Uint64
	framesOu atomic.Uint64
}

// Open 创建会话但不启动。ctx 是调用方（通常是网关连接）的生命周期：
// 它被取消，会话就被取消；租户被关闭，会话也被取消。
func (t *Tenant) Open(ctx context.Context, o OpenOptions) (*Session, error) {
	bm, ok := t.models[o.Profile]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, o.Profile)
	}
	if o.Mode < contract.Unary || o.Mode > contract.Duplex {
		return nil, fmt.Errorf("engine: invalid mode %d", o.Mode)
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
		t:     t,
		model: bm.model,
		param: o.Params,
		info: SessionInfo{
			Tenant: t.id, ID: newID(), Profile: o.Profile, Driver: bm.driver,
			Mode: o.Mode, Started: time.Now(),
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
		return nil, fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	if t.max > 0 && len(t.sessions) >= t.max {
		t.mu.Unlock()
		s.cancel()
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
	if p := specOf(s.model); p != nil {
		return *p, true
	}
	return contract.Spec{}, false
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

// Start 启动模型。只有第一次调用有效。
func (s *Session) Start() {
	if !s.started.CompareAndSwap(false, true) {
		return
	}
	in := make(chan contract.Frame)
	go s.pump(in)
	go func() {
		err := s.model.Run(s.ctx, contract.Call{
			Mode:   s.info.Mode,
			Params: s.param,
			In:     in,
			Out:    (*output)(s),
			Report: func(u contract.Usage) { s.t.e.hooks.Usage(s.info, u) },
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
			_ = s.out.Put(context.Background(), contract.Control(contract.CtlError, []byte(err.Error())))
		}
		s.out.Close()

		s.t.mu.Lock()
		delete(s.t.sessions, s.info.ID)
		s.t.mu.Unlock()

		s.err = err
		s.t.e.hooks.SessionEnd(s.info, Stats{
			Duration:    time.Since(s.info.Started),
			FirstOutput: time.Duration(s.firstOut.Load()),
			FramesIn:    s.framesIn.Load(),
			FramesOut:   s.framesOu.Load(),
			InDropped:   s.audioIn.Dropped(),
		}, err)
		close(s.done) // close 建立 happens-before：Done 之后读 s.err 是安全的
		s.t.e.sessions.Done()
	})
}

// output 是交给模型的 Sink：统一编号、补时间戳、记首帧延迟，然后交给 hub 扇出。
// 用"同一块内存的另一个类型"实现，避免 Session 自己暴露 Put 方法被网关误用。
type output Session

func (o *output) Put(ctx context.Context, f contract.Frame) error {
	s := (*Session)(o)
	if int(f.Kind) < len(s.outSeq) {
		f.Seq = s.outSeq[f.Kind].Add(1) - 1
	}
	elapsed := time.Since(s.info.Started)
	if f.TS == 0 {
		f.TS = elapsed.Microseconds()
	}
	if s.firstOut.CompareAndSwap(0, int64(elapsed)) {
		s.t.e.hooks.FirstOutput(s.info, elapsed)
	}
	s.framesOu.Add(1)
	return s.out.Put(ctx, f)
}
