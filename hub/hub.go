// Package hub 实现一对多分发：一个来源 → N 个订阅者，每个订阅者有自己的队列和策略。
//
// 贵的处理（识别、翻译、合成）只在来源处做一次，hub 只做零拷贝的扇出。
package hub

import (
	"context"
	"errors"
	"sync"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// ErrSlowConsumer：Reliable 订阅者的缓冲满了，被踢出。
//
// 为什么不阻塞等它：一对多时如果为一个慢的 Reliable 订阅者阻塞来源，所有人都会被拖慢；
// 而来源往往是实时语音，根本没法背压。所以在 hub 里 Reliable 的含义是
// "绝不静默丢字——跟不上就显式断开"，而不是"阻塞来源"。
var ErrSlowConsumer = errors.New("hub: reliable subscriber fell behind and was evicted")

// Hub 实现 contract.Sink，可以直接作为模型的输出。
type Hub struct {
	mu     sync.RWMutex
	subs   map[*Subscription]struct{}
	closed bool
}

// New 创建一个空 hub。
func New() *Hub { return &Hub{subs: map[*Subscription]struct{}{}} }

// Subscription 是一个订阅者的接收端。
type Subscription struct {
	h     *Hub
	q     *queue.Queue
	kinds uint32 // 位掩码；0 表示全部 Kind
}

// Subscribe 新增订阅者。kinds 为空表示接收全部 Kind。
//
// 按 Kind 过滤让一个客户端可以订阅两次：音频走 Realtime、文本/控制走 Reliable，
// 这样"策略按接收方设置"和"同一连接里既有音频又有文本"不再冲突。
// 在 Close 之后订阅会得到一个已关闭的订阅。
func (h *Hub) Subscribe(p queue.Policy, size int, kinds ...contract.Kind) *Subscription {
	s := &Subscription{h: h, q: queue.New(p, size)}
	for _, k := range kinds {
		s.kinds |= 1 << k
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		s.q.Close()
		return s
	}
	h.subs[s] = struct{}{}
	return s
}

// Put 把一帧分发给所有匹配的订阅者，永不阻塞：
// Realtime 订阅者满了丢最旧；Reliable 订阅者满了被踢出（ErrSlowConsumer）。
func (h *Hub) Put(ctx context.Context, f contract.Frame) error {
	var evicted []*Subscription
	h.mu.RLock()
	if h.closed {
		h.mu.RUnlock()
		return queue.ErrClosed
	}
	for s := range h.subs {
		if s.kinds != 0 && s.kinds&(1<<f.Kind) == 0 {
			continue
		}
		if s.q.Policy() == queue.Realtime {
			_ = s.q.Put(ctx, f) // Realtime 的 Put 不会阻塞
		} else if !s.q.Offer(f) {
			evicted = append(evicted, s)
		}
	}
	h.mu.RUnlock()
	for _, s := range evicted {
		s.remove(ErrSlowConsumer)
	}
	return nil
}

// Close 正常结束：关闭所有订阅者的队列（它们会先读完已缓冲的帧）。幂等。
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for s := range h.subs {
		s.q.Close()
	}
	clear(h.subs)
}

// Len 返回当前订阅者数量。
func (h *Hub) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// C 返回订阅者的接收 channel。
func (s *Subscription) C() <-chan contract.Frame { return s.q.C() }

// Err 返回订阅结束的原因：正常结束为 nil，被踢为 ErrSlowConsumer。
func (s *Subscription) Err() error { return s.q.Err() }

// Dropped 返回 Realtime 订阅者被丢弃的帧数。
func (s *Subscription) Dropped() uint64 { return s.q.Dropped() }

// Close 退订（幂等）。
func (s *Subscription) Close() { s.remove(nil) }

func (s *Subscription) remove(err error) {
	s.h.mu.Lock()
	delete(s.h.subs, s)
	s.h.mu.Unlock()
	s.q.CloseWithError(err)
}
