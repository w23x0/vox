package stream

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// 缓冲大小沿用网关的取值：音频 ≈1 秒（满了丢旧），文本/控制 512 帧（满了踢掉）。
const (
	audioBuf         = 50
	otherBuf         = 512
	handshakeTimeout = 10 * time.Second
	challengeSize    = 32
)

// HostOptions 是 Host 的配置。
type HostOptions struct {
	// Relay：接受别人的流转发进来（中继模式）。默认关闭：普通内核只托管自己发布的流，
	// 不会因为有人拿着别的流的有效凭证连上来，就变成一个替人转发的中继。
	Relay bool
	// AllowNew：不开 Relay 时，发布方要连的流还不存在，问它要不要建（pub 是发布方证明过的机器公钥，匿名为 nil）。
	// 调模型的中继靠它只给自己进程里的上行建流（「B 直接看 A 的字」：中继把字直接写进 A 的字幕流），
	// 别人拿着有效的发布凭证也不能把这里当成转发任意流的中继。
	AllowNew func(addr Addr, pub []byte) bool
	// Now：测试注入时钟。
	Now func() time.Time
}

// Host 托管若干个流，接受订阅方和发布方的连接（Serve）。
//
// 同一个类型两种用法：所有者在自己的内核里 Publish 一个流（持有密钥、负责加密）；
// 中继开 Relay 后，所有者把流转发进来（Publication.Forward），中继只按凭证放行、原样扇出，
// 手里没有任何私钥，看不到加密帧的内容。
type Host struct {
	opt HostOptions

	mu      sync.Mutex
	streams map[string]*hosted
	closed  bool
}

// NewHost 创建 Host。
func NewHost(o HostOptions) *Host {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Host{opt: o, streams: map[string]*hosted{}}
}

// Close 关闭所有流，断开所有连接。
func (h *Host) Close() {
	h.mu.Lock()
	sts := make([]*hosted, 0, len(h.streams))
	for _, st := range h.streams {
		sts = append(sts, st)
	}
	h.closed = true
	h.mu.Unlock()
	for _, st := range sts {
		st.close()
	}
}

// Streams 返回当前托管的流数量。
func (h *Host) Streams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

// Drop 关掉 a 这条流：断开它上面所有的订阅方和发布方（对方收到「流已关闭」）。没有这条流时返回 false。
// 调模型的中继靠它清掉长时间没人往里写字的流（见 nodegw）。
func (h *Host) Drop(a Addr) bool {
	st := h.lookup(a)
	if st == nil {
		return false
	}
	st.close()
	return true
}

func (h *Host) lookup(a Addr) *hosted {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streams[a.String()]
}

func (h *Host) add(st *hosted) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrStreamClosed
	}
	if _, ok := h.streams[st.addr.String()]; ok {
		return errors.New("stream: 流已存在")
	}
	h.streams[st.addr.String()] = st
	return nil
}

func (h *Host) remove(st *hosted) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streams[st.addr.String()] == st {
		delete(h.streams, st.addr.String())
	}
}

// hosted 是 Host 上的一个流。
type hosted struct {
	h       *Host
	addr    Addr
	out     *hub.Hub
	revoked *Revocations
	sealed  bool
	pub     *Publication // 所有者本地发布时非空

	mu         sync.Mutex
	conns      map[*serverConn]struct{}
	publishers int // 转发进来的发布方连接数；降到 0 时转发流结束
	closed     bool
}

func newHosted(h *Host, addr Addr, sealed bool) *hosted {
	return &hosted{h: h, addr: addr, out: hub.New(), revoked: NewRevocations(), sealed: sealed, conns: map[*serverConn]struct{}{}}
}

func (st *hosted) close() {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	conns := make([]*serverConn, 0, len(st.conns))
	for c := range st.conns {
		conns = append(conns, c)
	}
	st.mu.Unlock()
	st.h.remove(st)
	st.out.Close()
	for _, c := range conns {
		c.fail(ErrStreamClosed)
	}
}

// kick 断开凭证链里含有 ids 中任一层的连接。
func (st *hosted) kick(ids []TokenID) {
	st.mu.Lock()
	var hit []*serverConn
	for c := range st.conns {
		for _, have := range c.grant.IDs {
			for _, id := range ids {
				if have == id {
					hit = append(hit, c)
				}
			}
		}
	}
	st.mu.Unlock()
	for _, c := range hit {
		c.fail(ErrRevoked)
	}
}

// join / leave：证明了身份、带了 KEM 公钥的订阅方进出。所有者本地发布时直接交给 Publication；
// 转发流则告诉所有者本人的发布连接，由所有者重新验证后把密钥包给它。
//
// 订阅方和所有者的转发链路谁先连上都行：标记和名单在同一把锁下取，每一对（所有者链路，订阅方）
// 恰好报一次——订阅方先到就由所有者链路连上时补报（见 Serve），所有者先到就由这里直接报。
func (st *hosted) join(c *serverConn) {
	if st.pub != nil {
		st.pub.addMember(c.token, c.challenge, c.id, true)
		return
	}
	st.mu.Lock()
	c.joined = true
	owners := st.ownerConnsLocked()
	st.mu.Unlock()
	j := joinMsg{Token: c.token, Challenge: c.challenge, ID: c.id}
	for _, o := range owners {
		_ = o.sendJSON(msgJoin, j)
	}
}

func (st *hosted) leave(c *serverConn) {
	if st.pub != nil {
		st.pub.removeMember(c.id.Pub)
		return
	}
	st.mu.Lock()
	c.joined = false
	owners := st.ownerConnsLocked()
	st.mu.Unlock()
	for _, o := range owners {
		_ = o.sendJSON(msgLeave, leaveMsg{Pub: c.id.Pub})
	}
}

// ownerConnsLocked 是已经握手完（发过 welcome）的所有者发布连接：握手没完时插进 join 会打乱对方的握手。
func (st *hosted) ownerConnsLocked() []*serverConn {
	var out []*serverConn
	for c := range st.conns {
		if c.role == rolePublish && c.isOwner && c.ready {
			out = append(out, c)
		}
	}
	return out
}

// serverConn 是服务端的一条连接。发送加锁：帧、密钥、错误可能从不同 goroutine 发出。
type serverConn struct {
	st        *hosted
	conn      Conn
	ctx       context.Context
	cancel    context.CancelCauseFunc
	sendMu    sync.Mutex
	role      string
	grant     *Grant
	token     string
	challenge []byte
	id        *idProof // 已验证的身份证明；nil 表示匿名
	isOwner   bool
	ready     bool // 所有者连接：welcome 已发出（st.mu 保护）
	joined    bool // 订阅方：已经报给所有者（st.mu 保护）
}

func (c *serverConn) send(msg []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.conn.Send(c.ctx, msg)
}

func (c *serverConn) sendJSON(typ byte, v any) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return sendJSON(c.ctx, c.conn, typ, v)
}

// fail 告诉对端原因并断开。
func (c *serverConn) fail(err error) {
	c.sendMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	sendError(ctx, c.conn, err)
	cancel()
	c.sendMu.Unlock()
	c.cancel(err)
}

// Serve 在 conn 上跑服务端协议，直到连接结束。返回连接结束的原因（握手被拒时是对应的凭证错误）。
// conn 由 Serve 关闭。
func (h *Host) Serve(ctx context.Context, conn Conn) error {
	defer conn.Close()
	challenge := make([]byte, challengeSize)
	if _, err := rand.Read(challenge); err != nil {
		return err
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := conn.Send(hctx, append([]byte{msgChallenge}, challenge...)); err != nil {
		return err
	}
	msg, err := conn.Recv(hctx)
	if err != nil {
		return err
	}
	c, err := h.accept(msg, challenge)
	if err != nil {
		sendError(hctx, conn, err)
		return err
	}
	c.conn = conn
	c.ctx, c.cancel = context.WithCancelCause(ctx)
	defer c.cancel(nil)

	st := c.st
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		sendError(hctx, conn, ErrStreamClosed)
		return ErrStreamClosed
	}
	st.conns[c] = struct{}{}
	if c.role == rolePublish && st.pub == nil {
		st.publishers++
	}
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.conns, c)
		last := false
		if c.role == rolePublish && st.pub == nil {
			st.publishers--
			last = st.publishers == 0
		}
		st.mu.Unlock()
		if last {
			st.close()
		}
	}()

	w := welcomeMsg{Rights: c.grant.Rights.String(), Kinds: kindNames(c.grant.Kinds()), NotAfter: c.grant.NotAfter.Unix(), Sealed: st.sealed}
	if err := c.sendJSON(msgWelcome, w); err != nil {
		return err
	}
	// 凭证到期就断开：凭证只在握手时验一次，长连接不能因此一直有效。
	expire := time.AfterFunc(c.grant.NotAfter.Sub(h.opt.Now()), func() { c.fail(ErrExpired) })
	defer expire.Stop()

	if c.role == roleSubscribe {
		return c.runSubscriber()
	}
	if c.isOwner && st.pub == nil {
		// 所有者的转发链路晚于订阅方连上（或断过重连）时，把已经报到的订阅方补报一遍，否则它们等不到密钥。
		st.mu.Lock()
		c.ready = true
		var subs []joinMsg
		for o := range st.conns {
			if o.role == roleSubscribe && o.joined {
				subs = append(subs, joinMsg{Token: o.token, Challenge: o.challenge, ID: o.id})
			}
		}
		st.mu.Unlock()
		for _, j := range subs {
			_ = c.sendJSON(msgJoin, j)
		}
	}
	return c.runPublisher()
}

// accept 解析 hello、找到（或在中继上建立）流、验证凭证和身份。
func (h *Host) accept(msg, challenge []byte) (*serverConn, error) {
	if len(msg) == 0 || msg[0] != msgHello {
		return nil, fmt.Errorf("%w：第一条消息应是 hello", ErrBadRequest)
	}
	var hello helloMsg
	if err := decodeJSON(msg[1:], &hello); err != nil {
		return nil, err
	}
	if hello.V != protoVersion {
		return nil, fmt.Errorf("%w：不支持的协议版本 %d", ErrBadRequest, hello.V)
	}
	addr, err := ParseAddr(hello.Addr)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrBadRequest, err)
	}
	tok, err := ParseToken(hello.Token)
	if err != nil {
		return nil, err
	}
	var need Rights
	switch hello.Role {
	case roleSubscribe:
		need = RightSubscribe
	case rolePublish:
		need = RightPublish
	default:
		return nil, fmt.Errorf("%w：未知角色 %q", ErrBadRequest, hello.Role)
	}
	want, err := parseKinds(hello.Kinds)
	if err != nil {
		return nil, err
	}

	st := h.lookup(addr)
	var revoked func(TokenID) bool
	if st != nil {
		revoked = st.revoked.Revoked
	}
	grant, err := tok.Verify(addr, need, VerifyOptions{Now: h.opt.Now(), Revoked: revoked})
	if err != nil {
		return nil, err
	}
	var id *idProof
	if hello.ID != nil {
		if !hello.ID.verify(addr, challenge) {
			return nil, ErrHolder
		}
		id = hello.ID
	}
	if grant.Holder != nil {
		if id == nil {
			return nil, ErrHolderMissing
		}
		if !bytes.Equal(id.Pub, grant.Holder) {
			return nil, ErrHolder
		}
	}
	if len(want) > 0 {
		var ks []contract.Kind
		for _, k := range want {
			if grant.AllowsKind(k) {
				ks = append(ks, k)
			}
		}
		if len(ks) == 0 {
			return nil, fmt.Errorf("%w：凭证不允许请求的 Kind", ErrForbidden)
		}
		grant.kinds = kindMask(ks)
	}

	c := &serverConn{role: hello.Role, grant: grant, token: hello.Token, challenge: challenge, id: id}
	c.isOwner = id != nil && bytes.Equal(addr.Owner, id.Pub)

	if st == nil {
		var pub []byte
		if id != nil {
			pub = id.Pub
		}
		if hello.Role != rolePublish || !(h.opt.Relay || h.opt.AllowNew != nil && h.opt.AllowNew(addr, pub)) {
			return nil, ErrNoStream
		}
		st = newHosted(h, addr, hello.Sealed)
		if err := h.add(st); err != nil {
			// 两个发布方同时到：用先建好的那个。
			if st = h.lookup(addr); st == nil {
				return nil, err
			}
		}
	}
	c.st = st
	return c, nil
}

func (c *serverConn) runSubscriber() error {
	st := c.st
	// 订阅方不该发任何东西；读是为了及时发现对端断开。
	go func() {
		for {
			msg, err := c.conn.Recv(c.ctx)
			if err != nil {
				c.cancel(err)
				return
			}
			if len(msg) > 0 && msg[0] == msgError {
				c.cancel(ErrConnClosed)
				return
			}
			c.fail(fmt.Errorf("%w：订阅方不能发消息", ErrBadRequest))
			return
		}
	}()

	// 音频走 Realtime（跟不上丢旧），其余走 Reliable（跟不上踢掉）。控制帧总是订阅：
	// 密钥帧是协议的一部分，不受凭证的 Kind 限制，下面再按收件方过滤。
	var audio *hub.Subscription
	if c.grant.AllowsKind(contract.KindAudio) {
		audio = st.out.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
		defer audio.Close()
	}
	var others []contract.Kind
	for _, k := range []contract.Kind{contract.KindText, contract.KindImage, contract.KindControl} {
		if k == contract.KindControl || c.grant.AllowsKind(k) {
			others = append(others, k)
		}
	}
	other := st.out.Subscribe(queue.Reliable, otherBuf, others...)
	defer other.Close()
	// 先订阅再 join：所有者对 join 的回应就是一条密钥帧，订阅晚了会漏掉它。
	if c.id != nil && len(c.id.KEM) > 0 {
		st.join(c)
		defer st.leave(c)
	}

	var audioC <-chan contract.Frame
	if audio != nil {
		audioC = audio.C()
	}
	otherC := other.C()
	buf := make([]byte, 0, 4096)
	for {
		var f contract.Frame
		var ok bool
		select {
		case <-c.ctx.Done():
			return context.Cause(c.ctx)
		case f, ok = <-audioC:
			if !ok {
				audioC = nil
				continue
			}
		case f, ok = <-otherC:
			if !ok {
				if err := other.Err(); err != nil {
					c.fail(err)
					return err
				}
				c.fail(ErrStreamClosed)
				return ErrStreamClosed
			}
		}
		if f.Kind == contract.KindControl {
			if f.Codec == ctlKey {
				if c.id == nil || len(f.Data) < 32 || !bytes.Equal(f.Data[:32], c.id.Pub) {
					continue
				}
			} else if !c.grant.AllowsKind(contract.KindControl) {
				continue
			}
		}
		buf = encodeFrame(append(buf[:0], msgFrame), f)
		if len(buf) > MaxMessage {
			continue
		}
		if err := c.send(buf); err != nil {
			return err
		}
	}
}

func (c *serverConn) runPublisher() error {
	st := c.st
	for {
		msg, err := c.conn.Recv(c.ctx)
		if err != nil {
			if cause := context.Cause(c.ctx); cause != nil {
				return cause
			}
			return err
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgFrame:
			f, err := decodeFrame(msg[1:])
			if err != nil {
				c.fail(fmt.Errorf("%w：%v", ErrBadRequest, err))
				return err
			}
			if err := c.checkPublished(f); err != nil {
				c.fail(err)
				return err
			}
			if err := st.out.Put(c.ctx, f); err != nil {
				c.fail(ErrStreamClosed)
				return err
			}
		case msgRevoke:
			if !c.isOwner {
				c.fail(fmt.Errorf("%w：只有流所有者能撤销", ErrForbidden))
				return ErrForbidden
			}
			var r revokeMsg
			if err := decodeJSON(msg[1:], &r); err != nil {
				c.fail(err)
				return err
			}
			ids, err := parseTokenIDs(r.IDs)
			if err != nil {
				c.fail(err)
				return err
			}
			for _, id := range ids {
				st.revoked.Revoke(id, time.Unix(r.Until, 0))
			}
			st.kick(ids)
		case msgError:
			return ErrConnClosed
		default:
			c.fail(fmt.Errorf("%w：发布方发来未知消息 %d", ErrBadRequest, msg[0]))
			return ErrBadRequest
		}
	}
}

// checkPublished：发布方只能发凭证允许的 Kind；加密流里不能混进明文（防有发布权限的人
// 或被攻破的中继往流里塞内容）；密钥帧只认所有者本人。
func (c *serverConn) checkPublished(f contract.Frame) error {
	if f.IsControl(ctlKey) {
		if !c.isOwner {
			return fmt.Errorf("%w：只有流所有者能发密钥", ErrForbidden)
		}
		return nil
	}
	if !c.grant.AllowsKind(f.Kind) {
		return fmt.Errorf("%w：凭证不允许发 %s 帧", ErrForbidden, f.Kind)
	}
	if c.st.sealed && f.Codec != CodecSealed {
		return fmt.Errorf("%w：加密流里不能发明文帧", ErrBadRequest)
	}
	return nil
}
