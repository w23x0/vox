package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// 推字（op deliver）：见 proto.go 包注释。这里是来源证明、收字方的验证、两端的帮手函数。

// MaxDeliver 是一次调用最多推给几个收字方，防止拿一次调用去扇出到成百上千台。
const MaxDeliver = 16

// viaContext 区分来源证明和握手签名（握手内容以角色字节 'c' / 'n' 开头，挪不过来）。
const viaContext = "vox deliver via v1"

func viaMessage(tok *stream.Token, presenter ed25519.PublicKey) []byte {
	ids := tok.IDs()
	last := ids[len(ids)-1]
	var b bytes.Buffer
	b.WriteString(viaContext)
	b.WriteByte(0)
	b.Write(presenter)
	b.Write(last[:])
	return b.Bytes()
}

// ViaProof 由来源机器（A）签：允许 presenter 这台机器拿着 tok（A 从收字方签给它的凭证往下分的、绑定 presenter 的那张）
// 替 A 给收字方送字。证明绑定了这张凭证的末层，所以它跟着这张短期凭证一起过期，挪不到别的凭证上。
func ViaProof(origin *stream.Identity, tok *stream.Token, presenter ed25519.PublicKey) []byte {
	return stream.HolderProof(origin, tok.Addr(), viaMessage(tok, presenter))
}

// checkOrigin 确认这张送字凭证说得清「谁的字」：根层必须绑过持有者（来源机器）；出示方不是它时要有它签的来源证明。
func checkOrigin(addr stream.Addr, tok *stream.Token, g *stream.Grant, presenter ed25519.PublicKey, via []byte) (string, error) {
	if g.Origin == nil {
		return "", fmt.Errorf("%w：送字凭证必须绑定机器（不然不知道是谁的字）", stream.ErrHolderMissing)
	}
	if !g.Origin.Equal(presenter) && !stream.VerifyHolderProof(g.Origin, addr, viaMessage(tok, presenter), via) {
		return "", fmt.Errorf("%w：替人送字要有来源机器签的证明", stream.ErrHolder)
	}
	return stream.EncodeID(g.Origin), nil
}

// CheckDelegation 是收字方自己就是调模型那台时（A 把声音交给 B、B 在本机调）用的验证：
// d 是 A 在调用里带来的委托，self 是本机身份，presenter 是这次调用的调用方（A，握手里已证明）。
// 和推字握手一样验：凭证是本机签的、有送字权限、绑定的是本机（A 往下分时绑给了 B）、来源证明对得上；
// 另外来源必须就是调用方本人：别人不能拿着 A 的委托冒充 A 的字。返回来源机器 ID 和凭证。
func CheckDelegation(self *stream.Identity, d contract.Delegation, presenter ed25519.PublicKey, revoked func(stream.TokenID) bool, now time.Time) (string, *stream.Grant, error) {
	addr := stream.NodeAddr(self.PublicKey())
	tok, err := stream.ParseToken(d.Token)
	if err != nil {
		return "", nil, err
	}
	g, err := tok.Verify(addr, stream.RightDeliver, stream.VerifyOptions{Now: now, Revoked: revoked})
	if err != nil {
		return "", nil, err
	}
	if g.Holder == nil || !g.Holder.Equal(self.PublicKey()) {
		return "", nil, fmt.Errorf("%w：委托不是交给本机的", stream.ErrHolder)
	}
	origin, err := checkOrigin(addr, tok, g, self.PublicKey(), d.Via)
	if err != nil {
		return "", nil, err
	}
	if origin != stream.EncodeID(presenter) {
		return "", nil, fmt.Errorf("%w：委托的来源不是这次的调用方", stream.ErrHolder)
	}
	return origin, g, nil
}

// Delegate 是 A 这边生成委托：把收字方签给本机的送字凭证 token 往下分成只能送字、短期、绑定 x 的一张，再签来源证明。
// ttl 是这张委托的有效期（不会晚于原凭证）。
func Delegate(self *stream.Identity, token, url, x string, ttl time.Duration) (contract.Delegation, error) {
	tok, err := stream.ParseToken(token)
	if err != nil {
		return contract.Delegation{}, err
	}
	if tok.Rights()&stream.RightDeliver == 0 {
		return contract.Delegation{}, fmt.Errorf("%w：这张凭证没有送字权限", stream.ErrForbidden)
	}
	xp, err := stream.ParseID(x)
	if err != nil {
		return contract.Delegation{}, fmt.Errorf("node: 委托对象的机器 ID 不对：%w", err)
	}
	na := time.Now().Add(ttl)
	if tn := tok.NotAfter(); tn.Before(na) {
		na = tn
	}
	sub, err := tok.Attenuate(stream.Caveats{Rights: stream.RightDeliver, Holder: xp, NotAfter: na})
	if err != nil {
		return contract.Delegation{}, err
	}
	return contract.Delegation{
		Node:  stream.EncodeID(tok.Addr().Owner),
		URL:   url,
		Token: sub.String(),
		Via:   ViaProof(self, sub, xp),
	}, nil
}

// DelegateSignal 是 A 这边让 x 也能经常开节点牵线连到收字方 target：把本机的牵线凭证 token（常开节点主人签给本机的）
// 往下分成只能牵线、只能连 target、绑定 x、ttl 内有效（不晚于原凭证）的一张。x 拿它在那个常开节点上连不了别的节点，
// 也不能把自己挂上去（见 Accept 里对牵线凭证范围的检查）。
func DelegateSignal(token, target, x string, ttl time.Duration) (string, error) {
	tok, err := stream.ParseToken(token)
	if err != nil {
		return "", err
	}
	if tok.Rights()&stream.RightSignal == 0 {
		return "", fmt.Errorf("%w：这张凭证没有牵线权限", stream.ErrForbidden)
	}
	xp, err := stream.ParseID(x)
	if err != nil {
		return "", fmt.Errorf("node: 委托对象的机器 ID 不对：%w", err)
	}
	if _, err := stream.ParseID(target); err != nil {
		return "", fmt.Errorf("node: 收字方的机器 ID 不对：%w", err)
	}
	na := time.Now().Add(ttl)
	if tn := tok.NotAfter(); tn.Before(na) {
		na = tn
	}
	sub, err := tok.Attenuate(stream.Caveats{Rights: stream.RightSignal, Holder: xp, NotAfter: na, Scope: []string{target}})
	if err != nil {
		return "", err
	}
	return sub.String(), nil
}

// Deliver 在 conn 上握手（op deliver），返回之后用 Send 推帧、End 收尾、Recv 读到 io.EOF 拿结果（见 DeliverClose）。
// via 是来源证明：本机就是来源机器时为 nil。
func Deliver(ctx context.Context, conn stream.Conn, o DialOptions, via []byte) (*ClientCall, error) {
	return Open(ctx, conn, o, Request{Op: OpDeliver, Via: via})
}

// DeliverClose 告诉收字方送完了，等它的 done，返回它报的错误。
func DeliverClose(ctx context.Context, c *ClientCall) error {
	if err := c.End(ctx); err != nil {
		c.Close()
		return err
	}
	for {
		_, err := c.Recv(ctx)
		if err == io.EOF {
			_, res := c.Result()
			return res
		}
		if err != nil {
			c.Close()
			return err
		}
	}
}

// ServeDeliver 处理推字：Welcome 已发出之后调用，把收到的帧交给 put（只收文本和控制帧），
// 直到对方发 end（回 done）或出错（回错误）；返回时连接已关闭。
func (s *ServerConn) ServeDeliver(ctx context.Context, put func(contract.Frame) error) error {
	for {
		f, end, err := s.Recv(ctx)
		if err != nil {
			s.Done(err, nil)
			return err
		}
		if end {
			s.Done(nil, nil)
			return nil
		}
		if f.Kind != contract.KindText && f.Kind != contract.KindControl {
			err := fmt.Errorf("%w：推字只收文本和控制帧，收到 %s", ErrBadRequest, f.Kind)
			s.Done(err, nil)
			return err
		}
		if err := put(f); err != nil {
			s.Done(err, nil)
			return err
		}
	}
}

// NewPusher 把一条握手好的推字连接包成 contract.Pusher。它在后台读收字方的回音：收字方先结束这一路
// （被移出名单、关了「可以给我送字」、断开）时立刻知道原因（contract.PushWatcher），不用等下一个字推不出去。
func NewPusher(c *ClientCall) contract.Pusher {
	p := &pusher{c: c, done: make(chan struct{})}
	go p.read()
	return p
}

type pusher struct {
	c    *ClientCall
	done chan struct{} // 收字方结束了这一路（回了 done / 错误，或连接断了）
	err  error         // done 关闭后只读
	once sync.Once
	cerr error
}

// read 读到 done 为止。收字方在送字连接上只会回 done（或拒绝时的错误），中途没有别的消息。
func (p *pusher) read() {
	defer close(p.done)
	for {
		_, err := p.c.Recv(context.Background())
		if err == io.EOF {
			_, p.err = p.c.Result()
			if p.err == nil && !p.ended() {
				p.err = fmt.Errorf("%w：收字方提前结束了这一路", ErrClosed)
			}
			return
		}
		if err != nil {
			p.err = err
			return
		}
	}
}

func (p *pusher) Done() <-chan struct{} { return p.done }

// Err 是收字方结束这一路的原因；Done 关闭之前是 nil。
func (p *pusher) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

func (p *pusher) ended() bool {
	p.c.sendM.Lock()
	defer p.c.sendM.Unlock()
	return p.c.ended
}

func (p *pusher) Push(ctx context.Context, f contract.Frame) error {
	select {
	case <-p.done:
		return p.closedErr()
	default:
	}
	if err := p.c.Send(ctx, f); err != nil {
		// 多半是收字方刚断开：等一下回音，报它说的原因而不是笼统的写失败。
		select {
		case <-p.done:
			return p.closedErr()
		case <-time.After(time.Second):
		}
		return err
	}
	return nil
}

func (p *pusher) closedErr() error {
	if p.err != nil {
		return p.err
	}
	return fmt.Errorf("%w：收字方已结束这一路", ErrClosed)
}

func (p *pusher) Close() error {
	p.once.Do(func() {
		select {
		case <-p.done: // 收字方已经先结束了
			p.cerr = p.err
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), deliverCloseTimeout)
		defer cancel()
		if err := p.c.End(ctx); err != nil {
			p.c.Close()
			<-p.done
			p.cerr = err
			return
		}
		select {
		case <-p.done:
			p.cerr = p.err
		case <-ctx.Done():
			p.c.Close()
			<-p.done
			p.cerr = fmt.Errorf("%w：等收字方确认超时", ErrClosed)
		}
	})
	return p.cerr
}

// deliverCloseTimeout：送完之后等收字方确认的上限。
const deliverCloseTimeout = 5 * time.Second
