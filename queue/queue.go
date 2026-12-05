// Package queue 实现单个接收方的有界帧队列，以及两种满载策略。
package queue

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/w23x0/Vox/contract"
)

// Policy 决定队列满时生产者怎么办。
type Policy uint8

const (
	// Reliable：满了就阻塞等消费者（背压），可被 ctx 取消。一帧都不丢，用于文本/控制。
	Reliable Policy = iota
	// Realtime：满了丢最旧的一帧再放入新帧，并计数。延迟不累积，用于音频。
	Realtime
)

func (p Policy) String() string {
	if p == Realtime {
		return "realtime"
	}
	return "reliable"
}

// ErrClosed：向已关闭的队列放帧。
var ErrClosed = errors.New("queue: closed")

// Queue 是一个有界帧队列。底层就是带缓冲的 channel，消费者直接 range / select C()，
// 这比自己写条件变量更符合 Go 习惯，也能和 ctx.Done() 放在同一个 select 里。
//
// 难点在关闭：Go 里向已关闭的 channel 发送会 panic，而 Reliable 的生产者可能正阻塞在发送上。
// 做法是"两段式关闭"：先关 closing 信号把阻塞的生产者叫醒，再拿写锁关数据 channel。
// 生产者全程持读锁发送，所以数据 channel 只会在没人发送时被关闭。
type Queue struct {
	policy  Policy
	ch      chan contract.Frame
	closing chan struct{}
	once    sync.Once

	mu  sync.RWMutex // 生产者持读锁发送；Close 持写锁关闭 ch
	pmu sync.Mutex   // Realtime 多生产者时串行化"丢旧+放新"，避免一次多丢
	err error        // 关闭原因，受 mu 保护

	dropped atomic.Uint64
}

// New 创建容量为 size（至少 1）的队列。
func New(p Policy, size int) *Queue {
	if size < 1 {
		size = 1
	}
	return &Queue{policy: p, ch: make(chan contract.Frame, size), closing: make(chan struct{})}
}

// Put 按策略放入一帧。Realtime 永不阻塞；Reliable 满时阻塞，直到有空位、ctx 取消或队列关闭。
func (q *Queue) Put(ctx context.Context, f contract.Frame) error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	select {
	case <-q.closing:
		return ErrClosed
	default:
	}
	if q.policy == Realtime {
		q.putLatest(f)
		return nil
	}
	select {
	case q.ch <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-q.closing:
		return ErrClosed
	}
}

func (q *Queue) putLatest(f contract.Frame) {
	q.pmu.Lock()
	defer q.pmu.Unlock()
	for {
		select {
		case q.ch <- f:
			return
		default:
		}
		// 满了：从头部取走最旧的一帧丢掉。消费者可能同时取走了一帧，所以用非阻塞接收再重试。
		select {
		case <-q.ch:
			q.dropped.Add(1)
		default:
		}
	}
}

// Offer 非阻塞地尝试放入，满了或已关闭返回 false（不计入 Dropped）。
// 给 hub 用：hub 不能被任何一个订阅者阻塞。
func (q *Queue) Offer(f contract.Frame) bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	select {
	case <-q.closing:
		return false
	default:
	}
	select {
	case q.ch <- f:
		return true
	default:
		return false
	}
}

// C 返回消费端 channel。关闭后已缓冲的帧仍可读完，读完后 channel 关闭。
func (q *Queue) C() <-chan contract.Frame { return q.ch }

// Close 正常关闭（幂等）。
func (q *Queue) Close() { q.CloseWithError(nil) }

// CloseWithError 带原因关闭（幂等，以第一次为准）。消费者读完后可用 Err 查看原因。
func (q *Queue) CloseWithError(err error) {
	q.once.Do(func() {
		close(q.closing) // 先叫醒阻塞中的 Reliable 生产者，让它们释放读锁
		q.mu.Lock()
		q.err = err
		close(q.ch)
		q.mu.Unlock()
	})
}

// Err 返回关闭原因；未关闭或正常关闭为 nil。
func (q *Queue) Err() error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.err
}

// Dropped 返回 Realtime 策略下被丢弃的旧帧数。
func (q *Queue) Dropped() uint64 { return q.dropped.Load() }

// Policy 返回队列策略。
func (q *Queue) Policy() Policy { return q.policy }
