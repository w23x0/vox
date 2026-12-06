package node

import (
	"context"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// DeliverTTL 是给调模型那台签的写流凭证的有效期。它只在一次调用里用，长到够一场实时翻译即可。
const DeliverTTL = 24 * time.Hour

// DefaultOwnerLinger 是最后一次调用结束后，所有者链路在中继上再留多久。
//
// 中继上的流跟着所有者链路走（链路断了、中继自己的上行也没了，流就关，听的人被断开），所以留着链路就是
// 让流常驻：两次调用之间听的人一直连着、不用重找，撤销也照常即时生效。十分钟够覆盖「说一句、停一会儿、
// 再说一句」的用法；更久没人说话就断开，不让中继替一条闲着的流一直留着连接（中继那边还有自己的上限，
// 见 nodegw.DefaultDeliverIdle）。
const DefaultOwnerLinger = 10 * time.Minute

// DeliveryOptions 是 DeliveryWith 的配置。
type DeliveryOptions struct {
	// Linger：最后一次调用结束后所有者链路再留多久；零值 DefaultOwnerLinger，负数表示调用一结束就断。
	Linger time.Duration
}

// Delivery 让 p 的字由调模型的那台直接写进流，听的人在那台上订阅（「B 直接看 A 的字」）。
// 交给 engine.OpenOptions.Deliver。p 是发起方自己内核里的发布：它持有流密钥，负责验听的人、
// 包密钥、撤销；调模型的那台只拿到一张绑定它的凭证。
func Delivery(p *stream.Publication) *contract.Delivery { return DeliveryWith(p, DeliveryOptions{}) }

// DeliveryWith 同 Delivery，可配所有者链路留多久。同一个 p 每次开会话都可以新建一个 Delivery：
// 留着的链路按 (p, 那台) 记在包里，不跟着某个 Delivery 走。
func DeliveryWith(p *stream.Publication, o DeliveryOptions) *contract.Delivery {
	linger := o.Linger
	if linger == 0 {
		linger = DefaultOwnerLinger
	}
	return &contract.Delivery{
		Stream: p.Addr().String(),
		Sealed: p.Sealed(),
		Token: func(node string) (string, error) {
			pub, err := stream.ParseID(node)
			if err != nil {
				return "", err
			}
			r := stream.RightPublish
			if p.Sealed() {
				r |= stream.RightSubscribe // 订阅才能报到、拿到密钥
			}
			t, err := p.Issue(stream.Caveats{Rights: r, NotAfter: time.Now().Add(DeliverTTL), Holder: pub})
			if err != nil {
				return "", err
			}
			return t.String(), nil
		},
		Attach: func(ctx context.Context, node string, dial func(context.Context) (contract.MsgConn, error)) (func(), error) {
			return attachOwner(ctx, p, node, dial, linger)
		},
	}
}

// ownerKey / ownerLink：一条流（p）到一台中继（node）的所有者链路，由调用共用、按引用计数留着。
type ownerKey struct {
	pub  *stream.Publication
	node string
}

type ownerLink struct {
	key    ownerKey
	refs   int // 正在用它的调用数
	cancel context.CancelFunc
	idle   *time.Timer   // refs 降到 0 后开始计时，到点断开
	ready  chan struct{} // dial 完成（成功或失败）后关闭
	err    error         // dial 失败的原因
}

var owners = struct {
	sync.Mutex
	m map[ownerKey]*ownerLink
}{m: map[ownerKey]*ownerLink{}}

// attachOwner 拿到（或建好）p 到 node 的所有者链路并占用一次。
//
// 顺带断开 p 在别的中继上闲着（没有调用在用）的链路：A 这次换了一台中继，旧那台上的流该关掉，
// 听的人才会被断开、去新那台重找（Listen 在托管着流的那台上订阅）；不关的话听的人会一直挂在旧那台上收不到字。
func attachOwner(ctx context.Context, p *stream.Publication, node string, dial func(context.Context) (contract.MsgConn, error), linger time.Duration) (func(), error) {
	key := ownerKey{p, node}
	owners.Lock()
	var stale []*ownerLink
	for k, l := range owners.m {
		if k.pub == p && k.node != node && l.refs == 0 {
			stale = append(stale, l)
			delete(owners.m, k)
		}
	}
	l, ok := owners.m[key]
	if ok {
		l.refs++
		if l.idle != nil {
			l.idle.Stop()
			l.idle = nil
		}
	} else {
		l = &ownerLink{key: key, refs: 1, ready: make(chan struct{})}
		owners.m[key] = l
	}
	owners.Unlock()
	for _, s := range stale {
		s.stop()
	}

	if ok {
		select {
		case <-l.ready:
		case <-ctx.Done():
			l.release(linger)
			return nil, ctx.Err()
		}
		if l.err != nil {
			return nil, l.err // 失败的那次已经把它从表里拿掉了，不用 release
		}
		return l.releaser(linger), nil
	}

	conn, err := dial(ctx)
	if err != nil {
		owners.Lock()
		if owners.m[key] == l {
			delete(owners.m, key)
		}
		l.err = err
		owners.Unlock()
		close(l.ready)
		return nil, err
	}
	// 等中继接受了链路再返回：链路握手是异步的，不等的话短调用可能在它连上之前就结束，中继自己的上行
	// 一断、流就关了，链路再连过去只会碰到「没有这个流」。
	lctx, cancel := context.WithCancel(context.Background())
	up := make(chan struct{})
	fail := make(chan error, 1)
	go func() {
		err := p.Forward(lctx, conn, stream.ForwardOptions{OnReady: func() { close(up) }})
		fail <- err
		// 链路断了（中继清掉了流、网断了、发布关了）：从表里拿掉，下一次调用重连。
		owners.Lock()
		if owners.m[key] == l {
			delete(owners.m, key)
		}
		owners.Unlock()
		cancel()
	}()
	select {
	case <-up:
	case err = <-fail:
	case <-ctx.Done():
		err = ctx.Err()
	}
	owners.Lock()
	if err != nil {
		if owners.m[key] == l {
			delete(owners.m, key)
		}
		l.err = err
	}
	l.cancel = cancel
	gone := owners.m[key] != l // 连的期间被当成闲着的断开了（别的调用换了台）
	owners.Unlock()
	close(l.ready)
	if err != nil {
		cancel()
		return nil, err
	}
	if gone {
		cancel()
	}
	return l.releaser(linger), nil
}

// releaser 返回只生效一次的 release。
func (l *ownerLink) releaser(linger time.Duration) func() {
	var once sync.Once
	return func() { once.Do(func() { l.release(linger) }) }
}

func (l *ownerLink) release(linger time.Duration) {
	owners.Lock()
	defer owners.Unlock()
	l.refs--
	if l.refs > 0 || owners.m[l.key] != l {
		return
	}
	if linger < 0 {
		delete(owners.m, l.key)
		go l.stop()
		return
	}
	l.idle = time.AfterFunc(linger, func() {
		owners.Lock()
		if l.refs > 0 || owners.m[l.key] != l {
			owners.Unlock()
			return
		}
		delete(owners.m, l.key)
		owners.Unlock()
		l.stop()
	})
}

// stop 断开链路（还在 dial 的等它连上再断）。调用方已经把它从表里拿掉。
func (l *ownerLink) stop() {
	<-l.ready
	owners.Lock()
	cancel := l.cancel
	owners.Unlock()
	if cancel != nil {
		cancel()
	}
}

// OwnerLinks 是 p 现在留着的所有者链路连着的中继（机器 ID），给测试和界面看。
func OwnerLinks(p *stream.Publication) []string {
	owners.Lock()
	defer owners.Unlock()
	var out []string
	for k := range owners.m {
		if k.pub == p {
			out = append(out, k.node)
		}
	}
	return out
}
