package nodegw

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 「B 直接看 A 的字」的中继这一侧：调用方（A）在 call 里带 deliver，本机开会话之后把输出直接写进
// A 的字幕流。流托管在本机的 Streams 上，A 的所有者链路和听的人都连 StreamHandler。
//
// 本机在流里只是一个拿着 A 签的绑定凭证的发布方：加密流的密钥由 A 包给本机（本机也像听的人一样
// 证明身份订阅一下），换密钥时跟着换。本机调模型本来就看得到明文，加密防的是网络上和流入口上的旁人。

// NewStreamHost 建一个只给本机自己的上行建流的流托管（见 stream.HostOptions.AllowNew）：
// 别人拿着有效的发布凭证也不能在这里建流，只能连已经在的（A 的所有者链路）。
func NewStreamHost(id *stream.Identity) *stream.Host {
	self := id.PublicKey()
	return stream.NewHost(stream.HostOptions{AllowNew: func(_ stream.Addr, pub []byte) bool {
		return bytes.Equal(pub, self)
	}})
}

// StreamHandler 返回流入口（node.StreamPath）的 WebSocket handler。Streams 为空时回 404。
// 鉴权在流协议里（凭证 + 机器身份），和调用入口一样放在免令牌名单里。
func StreamHandler(s *Server) http.Handler {
	if s.Streams == nil {
		return http.NotFoundHandler()
	}
	return streamws.Handler(s.Streams, streamws.Options{})
}

// DefaultDeliverIdle 是代送的流在本机上最多闲多久。
//
// 流在调用之间常驻（A 留着所有者链路，见 node.DefaultOwnerLinger），听的人一直连着；但本机替别人托管流，
// 不能因为对方一直不断链路就永远留着。最后一次带这条流的调用结束后这么久没有新调用，就把流清掉，
// 所有者链路和听的人都会被断开（A 下次调用重新连上来，听的人自己重找）。比 A 那边留链路的时间长，
// 正常情况下是 A 先断。
const DefaultDeliverIdle = 30 * time.Minute

// deliveredStream 记一条代送的流在本机上有几个调用在写、闲了多久。
type deliveredStream struct {
	addr   stream.Addr
	active int
	idle   *time.Timer
}

// deliverBegin / deliverEnd：一次调用开始 / 结束往 addr 写字。最后一个结束后开始计闲置时间。
func (s *Server) deliverBegin(addr stream.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered == nil {
		s.delivered = map[string]*deliveredStream{}
	}
	d := s.delivered[addr.String()]
	if d == nil {
		d = &deliveredStream{addr: addr}
		s.delivered[addr.String()] = d
	}
	d.active++
	if d.idle != nil {
		d.idle.Stop()
		d.idle = nil
	}
}

func (s *Server) deliverEnd(addr stream.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.delivered[addr.String()]
	if d == nil {
		return
	}
	if d.active--; d.active > 0 {
		return
	}
	idle := s.DeliverIdle
	if idle <= 0 {
		idle = DefaultDeliverIdle
	}
	d.idle = time.AfterFunc(idle, func() {
		s.mu.Lock()
		if d.active > 0 || s.delivered[addr.String()] != d {
			s.mu.Unlock()
			return
		}
		delete(s.delivered, addr.String())
		s.mu.Unlock()
		s.Streams.Drop(addr)
	})
}

// 等密钥时最多缓多少帧、缓多久（A 的所有者链路连上、把密钥包过来之前出的字）。
const (
	deliverPendingMax = 256
	deliverWait       = 3 * time.Second
	deliverQueue      = 512
)

// deliverer 把一次会话的输出写进 A 的流。
type deliverer struct {
	s    *Server
	addr stream.Addr
	up   *stream.Uplink
	sub  *stream.Subscription // 加密流：拿密钥用
	in   chan contract.Frame
	key  chan struct{} // 有新密钥（容量 1，合并通知）
	end  chan struct{}
	ok   chan struct{} // run 退出

	dropped int
}

func (s *Server) startDeliver(ctx context.Context, d *node.Deliver) (*deliverer, error) {
	if s.Streams == nil {
		return nil, fmt.Errorf("%w：本机没开流入口", node.ErrNoDeliver)
	}
	tok, err := stream.ParseToken(d.Token)
	if err != nil {
		return nil, err
	}
	if tok.Addr().String() != d.Stream {
		return nil, fmt.Errorf("%w：deliver 的凭证不是这条流的", node.ErrBadRequest)
	}
	serve := func() stream.Conn {
		a, b := stream.Pipe()
		go func() { _ = s.Streams.Serve(context.Background(), b) }()
		return a
	}
	// 先记上「有调用在写」：上行一连上流就在了，这期间闲置计时不能把它清掉。
	s.deliverBegin(tok.Addr())
	ok := false
	defer func() {
		if !ok {
			s.deliverEnd(tok.Addr())
		}
	}()
	up, err := stream.NewUplink(ctx, serve(), stream.UplinkOptions{Token: d.Token, Identity: s.Identity, AwaitKey: d.Sealed})
	if err != nil {
		return nil, err
	}
	dl := &deliverer{s: s, addr: tok.Addr(), up: up, in: make(chan contract.Frame, deliverQueue), key: make(chan struct{}, 1),
		end: make(chan struct{}), ok: make(chan struct{})}
	if !up.HasKey() {
		dl.sub, err = stream.Subscribe(ctx, serve(), stream.SubscribeOptions{
			Token: d.Token, Identity: s.Identity, Kinds: []contract.Kind{contract.KindControl},
			OnKey: func(k stream.Key) {
				if up.SetKey(k) == nil {
					select {
					case dl.key <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil {
			up.Close()
			return nil, err
		}
		go func() {
			for range dl.sub.C() { // 只为拿密钥；流里的控制帧本机用不着
			}
		}()
	}
	go dl.run()
	ok = true
	return dl, nil
}

// put 交一帧出去，不阻塞会话的输出循环（写流卡住只丢字幕，不拖慢回给 A 的那份）。
func (dl *deliverer) put(f contract.Frame) {
	select {
	case dl.in <- f:
	default:
		dl.dropped++
	}
}

func (dl *deliverer) run() {
	defer close(dl.ok)
	ctx := context.Background()
	var pending []contract.Frame
	var since time.Time
	flush := func() {
		if !dl.up.HasKey() {
			return
		}
		for _, f := range pending {
			_ = dl.up.Put(ctx, f)
		}
		pending = pending[:0]
	}
	send := func(f contract.Frame) {
		if !dl.up.HasKey() {
			if len(pending) == 0 {
				since = time.Now()
			}
			if pending = append(pending, f); len(pending) > deliverPendingMax {
				pending = pending[1:]
				dl.dropped++
			}
			return
		}
		flush()
		_ = dl.up.Put(ctx, f)
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case f := <-dl.in:
			send(f)
		case <-dl.key:
			flush()
		case <-tick.C:
			if len(pending) > 0 && time.Since(since) > deliverWait {
				dl.dropped += len(pending) // 一直没拿到密钥（A 的所有者链路没连上）：丢掉，不攒着
				pending = pending[:0]
			}
		case <-dl.end:
			// 会话已经结束、不会再有新帧：把排着的写完；还在等密钥的再等一会儿（短会话可能比密钥先到头）。
			for len(dl.in) > 0 {
				send(<-dl.in)
			}
			deadline := time.NewTimer(deliverWait)
			defer deadline.Stop()
			for len(pending) > 0 && !dl.up.HasKey() {
				select {
				case <-dl.key:
				case <-deadline.C:
					dl.dropped += len(pending)
					return
				}
			}
			flush()
			return
		}
	}
}

// close 写完排着的帧，断开上行和拿密钥的订阅。
func (dl *deliverer) close() {
	close(dl.end)
	<-dl.ok
	dl.up.Close()
	if dl.sub != nil {
		dl.sub.Close()
	}
	dl.s.deliverEnd(dl.addr)
}

// listenerRTT 是一个听众最近一次 ping 本机量到的往返。ids 是他出示的凭证链，据此判断报给谁：
// 只报给凭证链是它前缀的调用方（也就是把「只能量」凭证分给他的那台）。
type listenerRTT struct {
	pub ed25519.PublicKey
	rtt time.Duration
	at  time.Time
	ids []stream.TokenID
}

// 听众延迟记多久、最多记多少条：听的人每半分钟左右量一次，两分钟没量就当他不在了。
const (
	listenerTTL = 2 * time.Minute
	listenerMax = 4096
)

func (s *Server) recordListener(c node.Caller, rtt time.Duration) {
	if rtt <= 0 || c.Grant == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listeners == nil {
		s.listeners = map[string]listenerRTT{}
	}
	now := time.Now()
	if len(s.listeners) >= listenerMax {
		for k, l := range s.listeners {
			if now.Sub(l.at) > listenerTTL {
				delete(s.listeners, k)
			}
		}
		if len(s.listeners) >= listenerMax {
			return
		}
	}
	// 同一台机器可能拿着几张不同来源的凭证来量（几个人都分给了它），按机器 + 凭证链分开记。
	key := c.ID + "|" + fmt.Sprint(c.Grant.IDs)
	s.listeners[key] = listenerRTT{pub: c.Pub, rtt: rtt, at: now, ids: slices.Clone(c.Grant.IDs)}
}

// listenersFor 是凭证链挂在 c 之下的听众（不含 c 自己），同一台取最近量的那次。
func (s *Server) listenersFor(c node.Caller) []node.ListenerRTT {
	if c.Grant == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	best := map[string]listenerRTT{}
	for k, l := range s.listeners {
		if now.Sub(l.at) > listenerTTL {
			delete(s.listeners, k)
			continue
		}
		if len(l.ids) <= len(c.Grant.IDs) || !slices.Equal(l.ids[:len(c.Grant.IDs)], c.Grant.IDs) || l.pub.Equal(c.Pub) {
			continue
		}
		id := stream.EncodeID(l.pub)
		if b, ok := best[id]; !ok || l.at.After(b.at) {
			best[id] = l
		}
	}
	out := make([]node.ListenerRTT, 0, len(best))
	for id, l := range best {
		out = append(out, node.ListenerRTT{ID: id, RTTUS: max(l.rtt.Microseconds(), 1), Age: int64(now.Sub(l.at) / time.Second)})
	}
	slices.SortFunc(out, func(a, b node.ListenerRTT) int { return cmpStr(a.ID, b.ID) })
	return out
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
