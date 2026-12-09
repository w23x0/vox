// Package captionbus 是外壳里唯一的一份字幕和样式：流水线、插件推来的字幕都发到这里，
// 悬浮窗、主窗口、本地字幕页、插件都从这里订阅。格式就是 captionfeed v1 的快照（带可选的 speaker）。
//
// 新订阅者先拿到当前的显示设置（样式 + 隐藏哪几路）和**还没定稿**的句子，之后是实时的快照。
// 已经定稿的旧句子不补发：插件（比如 VRChat 聊天框）重连时不会把说过的话再发一遍。
//
// 订阅者跟不上（缓冲满）就被断开（Sub.Done 关闭），由它自己重新订阅；不为一个慢的订阅者拖住流水线。
package captionbus

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/captionfeed"
)

// KeepOpen 是最多记住多少句还没定稿的话（新订阅者补发用）。流水线中途停掉时会留下没定稿的句子，靠它兜住。
const KeepOpen = 60

// Display 是显示设置：所有显示出口（悬浮窗、本地字幕页、插件）共用的一份。
type Display struct {
	// Style 是字幕样式（captionstyle.Style 的 JSON）。
	Style json.RawMessage `json:"style"`
	// Hidden 是外壳当前不显示的路（比如悬浮字幕没勾「我说的也显示」时是 ["speak"]）。显示出口照这个过滤。
	Hidden []string `json:"hidden,omitempty"`
}

// Message 是推给订阅者的一条消息：要么是字幕快照，要么是新的显示设置。
type Message struct {
	Caption *captionfeed.Snapshot
	Display *Display
}

// Info 描述一个具名订阅者（插件），主窗口拿它显示「这条流水线的输出接给了哪些插件」。
type Info struct {
	Name    string   `json:"name"`
	Streams []string `json:"streams"` // 空 = 全部
}

// Bus 是字幕总线。零值不可用，用 New。
type Bus struct {
	start time.Time

	mu       sync.Mutex
	display  Display
	open     map[key]captionfeed.Snapshot // 还没定稿的句子：每个 key 的最新一条
	order    []key                        // open 的进入顺序
	subs     map[*Sub]struct{}
	onChange func() // 具名订阅者增减时调用（不持锁）
}

type key struct{ stream, id, role string }

// New 返回一条空总线。快照的 t 从这一刻起算。
func New() *Bus {
	return &Bus{start: time.Now(), open: map[key]captionfeed.Snapshot{}, subs: map[*Sub]struct{}{}}
}

// OnChange 设置具名订阅者增减时的回调（只能在开始使用前设一次）。
func (b *Bus) OnChange(f func()) { b.onChange = f }

// Publish 发一条快照：打上时间（t = 总线启动以来的毫秒数），推给所有订阅了这一路的订阅者，返回打过时间的快照。
func (b *Bus) Publish(s captionfeed.Snapshot) captionfeed.Snapshot {
	b.mu.Lock()
	s.T = time.Since(b.start).Milliseconds() // 在锁里取：推给各订阅者的 t 不减
	k := key{s.Stream, s.ID, s.Role}
	if s.Final {
		if _, ok := b.open[k]; ok {
			delete(b.open, k)
			b.order = slices.DeleteFunc(b.order, func(x key) bool { return x == k })
		}
	} else {
		if _, ok := b.open[k]; !ok {
			b.order = append(b.order, k)
			if len(b.order) > KeepOpen {
				delete(b.open, b.order[0])
				b.order = b.order[1:]
			}
		}
		b.open[k] = s
	}
	var dropped bool
	for sub := range b.subs {
		if sub.wants(s.Stream) && !sub.send(Message{Caption: &s}) {
			dropped = b.removeLocked(sub) || dropped
		}
	}
	b.mu.Unlock()
	if dropped {
		b.changed()
	}
	return s
}

// SetDisplay 换显示设置，推给所有订阅者。
func (b *Bus) SetDisplay(d Display) {
	b.mu.Lock()
	d.Hidden = slices.Clone(d.Hidden)
	b.display = d
	var dropped bool
	for sub := range b.subs {
		if !sub.send(Message{Display: &d}) {
			dropped = b.removeLocked(sub) || dropped
		}
	}
	b.mu.Unlock()
	if dropped {
		b.changed()
	}
}

// Display 返回当前的显示设置。
func (b *Bus) Display() Display {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.display
}

// Sub 是一个订阅。
type Sub struct {
	bus     *Bus
	info    Info
	streams map[string]bool // nil = 全部
	c       chan Message
	done    chan struct{}
	once    sync.Once
}

// Subscribe 订阅 streams 这几路（空 = 全部）。name 非空时算具名订阅者（插件），出现在 Subscribers 里。
// buf 是缓冲的消息数；满了就断开这个订阅。返回时缓冲里已经放好：当前显示设置，加上这几路还没定稿的句子。
func (b *Bus) Subscribe(name string, streams []string, buf int) *Sub {
	if buf < KeepOpen+2 {
		buf = KeepOpen + 2 // 至少放得下初始状态
	}
	sub := &Sub{bus: b, info: Info{Name: name, Streams: slices.Clone(streams)}, c: make(chan Message, buf), done: make(chan struct{})}
	if len(streams) > 0 {
		sub.streams = map[string]bool{}
		for _, s := range streams {
			sub.streams[s] = true
		}
	}
	b.mu.Lock()
	d := b.display
	sub.c <- Message{Display: &d}
	for _, k := range b.order {
		if sub.wants(k.stream) {
			s := b.open[k]
			sub.c <- Message{Caption: &s}
		}
	}
	b.subs[sub] = struct{}{}
	b.mu.Unlock()
	if name != "" {
		b.changed()
	}
	return sub
}

// Subscribers 返回当前的具名订阅者（按名字排序）。
func (b *Bus) Subscribers() []Info {
	b.mu.Lock()
	out := []Info{}
	for sub := range b.subs {
		if sub.info.Name != "" {
			out = append(out, sub.info)
		}
	}
	b.mu.Unlock()
	slices.SortFunc(out, func(x, y Info) int {
		if x.Name < y.Name {
			return -1
		}
		if x.Name > y.Name {
			return 1
		}
		return 0
	})
	return out
}

// C 是消息通道。订阅被断开（Close，或跟不上被踢）后不再有新消息，Done 关闭。
func (s *Sub) C() <-chan Message { return s.c }

// Done 在订阅结束后关闭。
func (s *Sub) Done() <-chan struct{} { return s.done }

// Close 结束订阅。幂等。
func (s *Sub) Close() {
	s.bus.mu.Lock()
	removed := s.bus.removeLocked(s)
	s.bus.mu.Unlock()
	if removed {
		s.bus.changed()
	}
}

func (s *Sub) wants(stream string) bool { return s.streams == nil || s.streams[stream] }

// send 不阻塞地放进缓冲；满了返回 false。调用方持有 bus.mu。
func (s *Sub) send(m Message) bool {
	select {
	case s.c <- m:
		return true
	default:
		return false
	}
}

// removeLocked 摘掉订阅并关闭 Done；返回它是不是一个刚被摘掉的具名订阅者。调用方持有 b.mu。
func (b *Bus) removeLocked(s *Sub) bool {
	if _, ok := b.subs[s]; !ok {
		return false
	}
	delete(b.subs, s)
	s.once.Do(func() { close(s.done) })
	return s.info.Name != ""
}

func (b *Bus) changed() {
	if b.onChange != nil {
		b.onChange()
	}
}
