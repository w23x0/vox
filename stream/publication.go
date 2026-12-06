package stream

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// PublishOptions 是 Host.Publish 的配置。
type PublishOptions struct {
	// Plain：不加密。给「中继替你调模型」这类本来就要让中继看到内容的场景；
	// 默认加密，中继和网络上的人只看得到密文。
	Plain bool
	// Addr 非 nil 时沿用这个地址而不是随机新建：所有者重启后，之前签出去的订阅凭证还能用。
	// Owner 必须是发布者自己；撤销名单不随地址保存，调用方要自己重新 Revoke（见 node.Captions）。
	Addr *Addr
}

// Publication 是所有者在自己内核里发布的一个流：持有身份私钥和流密钥，负责编号、加密、
// 给订阅方发密钥、撤销，以及把流转发到中继（Forward）。
type Publication struct {
	h     *Host
	owner *Identity
	st    *hosted
	plain bool

	putMu  sync.Mutex // 编号、加密、放进 hub 必须串行，否则同一 Kind 的帧可能乱序
	seq    map[contract.Kind]uint64
	key    Key
	sealer *Sealer

	mu      sync.Mutex
	members map[string]*member
	links   map[*forwardLink]struct{}
	closed  bool
}

// member 是一台证明了身份、凭证有效的订阅方机器。同一台机器可能有几条连接（直连和经中继同时连着），
// 所以按身份公钥计数，最后一条断开才算离开。
type member struct {
	kem      []byte
	refs     int
	ids      [][]TokenID // 它出示过的凭证链，撤销时据此把它踢出成员表
	notAfter time.Time
}

// Publish 在 h 上发布一个新流，地址由 owner 的公钥和一个随机编号组成。
func (h *Host) Publish(owner *Identity, o PublishOptions) (*Publication, error) {
	var addr Addr
	var err error
	if o.Addr != nil {
		if !o.Addr.Owner.Equal(owner.PublicKey()) || o.Addr.ID == (Addr{}).ID {
			return nil, errors.New("stream: 沿用的地址不是这个所有者的流地址")
		}
		addr = Addr{Owner: append(ed25519.PublicKey(nil), o.Addr.Owner...), ID: o.Addr.ID}
	} else if addr, err = NewAddr(owner.PublicKey()); err != nil {
		return nil, err
	}
	p := &Publication{h: h, owner: owner, plain: o.Plain, seq: map[contract.Kind]uint64{},
		members: map[string]*member{}, links: map[*forwardLink]struct{}{}}
	if !o.Plain {
		if p.key, err = NewKey(1); err != nil {
			return nil, err
		}
		if p.sealer, err = NewSealer(addr, p.key); err != nil {
			return nil, err
		}
	}
	p.st = newHosted(h, addr, !o.Plain)
	p.st.pub = p
	if err := h.add(p.st); err != nil {
		return nil, err
	}
	return p, nil
}

// Addr 返回流地址。
func (p *Publication) Addr() Addr { return p.st.addr }

// Sealed 报告这个流是否加密。
func (p *Publication) Sealed() bool { return !p.plain }

// Key 返回当前纪元的流密钥。分享链接里可以带上它（拿到链接的人不必证明身份就能解密）；
// 不想这样就只发凭证，让订阅方用机器身份连上来，由这里把密钥包给它。
func (p *Publication) Key() (Key, bool) {
	p.putMu.Lock()
	defer p.putMu.Unlock()
	return p.key, !p.plain
}

// Issue 给这个流签发一张根凭证。
func (p *Publication) Issue(c Caveats) (*Token, error) { return Issue(p.owner, p.st.addr, c) }

// Put 发布一帧。Seq 为 0 时按 Kind 自动编号；自带编号必须在同一 Kind 内递增。
func (p *Publication) Put(ctx context.Context, f contract.Frame) error {
	if f.IsControl(ctlKey) {
		return fmt.Errorf("%w：%s 是保留的控制帧名", ErrBadRequest, ctlKey)
	}
	p.putMu.Lock()
	defer p.putMu.Unlock()
	if f.Seq == 0 {
		f.Seq = p.seq[f.Kind] + 1
	} else if f.Seq <= p.seq[f.Kind] {
		return fmt.Errorf("stream: %s 帧序号 %d 没有递增（上一个 %d）", f.Kind, f.Seq, p.seq[f.Kind])
	}
	if f.TS == 0 {
		f.TS = p.h.opt.Now().UnixMilli()
	}
	out := f
	if !p.plain {
		var err error
		if out, err = p.sealer.Seal(f); err != nil {
			return err
		}
	}
	p.seq[f.Kind] = f.Seq
	return p.st.out.Put(ctx, out)
}

// Rotate 换一把新纪元的密钥：先把新密钥逐个包给当前成员（作为密钥帧发出去），再开始用新密钥加密。
// 撤销后调用它，被撤销的机器拿不到新密钥，之后的内容就看不到了。
func (p *Publication) Rotate(ctx context.Context) error {
	if p.plain {
		return errors.New("stream: 不加密的流没有密钥可换")
	}
	p.putMu.Lock()
	defer p.putMu.Unlock()
	next, err := p.key.Next()
	if err != nil {
		return err
	}
	now := p.h.opt.Now()
	p.mu.Lock()
	type rcpt struct {
		pub string
		kem []byte
	}
	var rs []rcpt
	for pub, m := range p.members {
		if !m.notAfter.After(now) {
			delete(p.members, pub) // 凭证过期的成员不再发新密钥
			continue
		}
		rs = append(rs, rcpt{pub, m.kem})
	}
	p.mu.Unlock()
	for _, r := range rs {
		if err := p.sendKeyLocked(ctx, []byte(r.pub), r.kem, next); err != nil {
			return err
		}
	}
	if err := p.sealer.Rekey(next); err != nil {
		return err
	}
	p.key = next
	return nil
}

// Revoke 撤销凭证链里的某一层（它以下的所有凭证一起失效），记到 until 为止；
// 断开正在用它的连接，并通知所有转发链路上的中继。已经拿到密钥的机器要靠 Rotate 才看不到之后的内容。
func (p *Publication) Revoke(id TokenID, until time.Time) {
	p.st.revoked.Revoke(id, until)
	p.st.kick([]TokenID{id})
	p.mu.Lock()
	for pub, m := range p.members {
		for _, ids := range m.ids {
			if containsID(ids, id) {
				delete(p.members, pub)
				break
			}
		}
	}
	links := make([]*forwardLink, 0, len(p.links))
	for l := range p.links {
		links = append(links, l)
	}
	p.mu.Unlock()
	for _, l := range links {
		l.sendRevoke(map[TokenID]time.Time{id: until})
	}
}

// RevokeToken 撤销 t 本身（它的最后一层），记到它的过期时间。
func (p *Publication) RevokeToken(t *Token) {
	ids := t.IDs()
	p.Revoke(ids[len(ids)-1], t.NotAfter())
}

// Members 返回当前持有密钥的成员机器数。
func (p *Publication) Members() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.members)
}

// Close 结束这个流：断开所有订阅方和转发链路。
func (p *Publication) Close() {
	p.mu.Lock()
	p.closed = true
	links := make([]*forwardLink, 0, len(p.links))
	for l := range p.links {
		links = append(links, l)
	}
	p.mu.Unlock()
	for _, l := range links {
		l.cancel(ErrStreamClosed)
	}
	p.st.close()
}

func containsID(ids []TokenID, id TokenID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// addMember 处理一个证明了身份的订阅方：验证（经中继转来的不信中继，自己重新验）、记成员、
// 把当前密钥包给它。返回是否成功加入。
func (p *Publication) addMember(token string, challenge []byte, id *idProof, verified bool) bool {
	if p.plain || id == nil || len(id.KEM) == 0 {
		return false
	}
	tok, err := ParseToken(token)
	if err != nil {
		return false
	}
	g, err := tok.Verify(p.st.addr, RightSubscribe, VerifyOptions{Now: p.h.opt.Now(), Revoked: p.st.revoked.Revoked})
	if err != nil {
		return false
	}
	if !verified {
		if !id.verify(p.st.addr, challenge) {
			return false
		}
		if g.Holder != nil && !bytes.Equal(g.Holder, id.Pub) {
			return false
		}
	}
	p.putMu.Lock()
	defer p.putMu.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	m := p.members[string(id.Pub)]
	if m == nil {
		m = &member{}
		p.members[string(id.Pub)] = m
	}
	m.kem = id.KEM
	m.refs++
	m.ids = append(m.ids, g.IDs)
	if g.NotAfter.After(m.notAfter) {
		m.notAfter = g.NotAfter
	}
	p.mu.Unlock()
	// 每次加入都重发一次当前密钥：新连上的那条连接需要它。
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return p.sendKeyLocked(ctx, id.Pub, id.KEM, p.key) == nil
}

func (p *Publication) removeMember(pub []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.members[string(pub)]
	if m == nil {
		return
	}
	if m.refs--; m.refs <= 0 {
		delete(p.members, string(pub))
	}
}

// sendKeyLocked 把 k 包给一台机器，作为密钥帧放进流里。调用方持有 putMu。
func (p *Publication) sendKeyLocked(ctx context.Context, pub, kem []byte, k Key) error {
	env, err := WrapKey(p.owner, p.st.addr, kem, k)
	if err != nil {
		return err
	}
	return p.st.out.Put(ctx, keyFrame(pub, env))
}

// ForwardOptions 是 Publication.Forward 的配置。
type ForwardOptions struct {
	// TTL：发给自己的发布凭证的有效期，到期中继会断开链路，调用方重连即可。零值 24 小时。
	TTL time.Duration
	// OnReady：中继接受了链路、撤销名单也补发了之后调用一次（可为 nil）。调用方据此确认流在中继上
	// 有了所有者链路撑着，再放手让别的发布方断开。
	OnReady func()
}

// forwardLink 是一条到中继的转发链路。
type forwardLink struct {
	p      *Publication
	conn   Conn
	ctx    context.Context
	cancel context.CancelCauseFunc
	sendMu sync.Mutex
	joined map[string]int // 经这条链路加入的成员，链路断开时一并移除
	jmu    sync.Mutex
}

func (l *forwardLink) send(msg []byte) error {
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	return l.conn.Send(l.ctx, msg)
}

func (l *forwardLink) sendRevoke(entries map[TokenID]time.Time) {
	byUntil := map[int64][]string{}
	for id, until := range entries {
		byUntil[until.Unix()] = append(byUntil[until.Unix()], hex.EncodeToString(id[:]))
	}
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	for until, ids := range byUntil {
		_ = sendJSON(l.ctx, l.conn, msgRevoke, revokeMsg{IDs: ids, Until: until})
	}
}

// Forward 把这个流转发到 conn 另一端的中继，直到链路断开或 ctx 取消。中继上的订阅方由中继按凭证放行，
// 证明了身份的订阅方会经中继报到这里，由这里重新验证后把密钥包给它们。conn 由 Forward 关闭。
func (p *Publication) Forward(ctx context.Context, conn Conn, o ForwardOptions) error {
	defer conn.Close()
	if o.TTL == 0 {
		o.TTL = 24 * time.Hour
	}
	tok, err := p.Issue(Caveats{Rights: RightPublish, NotAfter: p.h.opt.Now().Add(o.TTL)})
	if err != nil {
		return err
	}
	hctx, hcancel := context.WithTimeout(ctx, handshakeTimeout)
	_, err = clientHello(hctx, conn, p.st.addr, tok.String(), rolePublish, nil, p.owner, false, !p.plain)
	hcancel()
	if err != nil {
		return err
	}

	l := &forwardLink{p: p, conn: conn, joined: map[string]int{}}
	l.ctx, l.cancel = context.WithCancelCause(ctx)
	defer l.cancel(nil)

	// 先订阅流，再登记链路、补发撤销名单：这之后的帧和撤销都不会漏。
	audio := p.st.out.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	defer audio.Close()
	other := p.st.out.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	defer other.Close()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrStreamClosed
	}
	p.links[l] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.links, l)
		p.mu.Unlock()
		l.jmu.Lock()
		for pub, n := range l.joined {
			for range n {
				p.removeMember([]byte(pub))
			}
		}
		l.jmu.Unlock()
	}()
	if e := p.st.revoked.entries(); len(e) > 0 {
		l.sendRevoke(e)
	}
	if o.OnReady != nil {
		o.OnReady()
	}

	go l.readLoop()

	audioC, otherC := audio.C(), other.C()
	buf := make([]byte, 0, 4096)
	for {
		var f contract.Frame
		var ok bool
		select {
		case <-l.ctx.Done():
			return context.Cause(l.ctx)
		case f, ok = <-audioC:
			if !ok {
				audioC = nil
				continue
			}
		case f, ok = <-otherC:
			if !ok {
				if err := other.Err(); err != nil {
					return err
				}
				return ErrStreamClosed
			}
		}
		buf = encodeFrame(append(buf[:0], msgFrame), f)
		if len(buf) > MaxMessage {
			continue
		}
		if err := l.send(buf); err != nil {
			return err
		}
	}
}

// readLoop 处理中继发来的 join / leave / error。
func (l *forwardLink) readLoop() {
	for {
		msg, err := l.conn.Recv(l.ctx)
		if err != nil {
			l.cancel(err)
			return
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgJoin:
			var j joinMsg
			if decodeJSON(msg[1:], &j) != nil || j.ID == nil {
				continue
			}
			if l.p.addMember(j.Token, j.Challenge, j.ID, false) {
				l.jmu.Lock()
				l.joined[string(j.ID.Pub)]++
				l.jmu.Unlock()
			}
		case msgLeave:
			var lv leaveMsg
			if decodeJSON(msg[1:], &lv) != nil {
				continue
			}
			l.jmu.Lock()
			if l.joined[string(lv.Pub)] > 0 {
				l.joined[string(lv.Pub)]--
				l.p.removeMember(lv.Pub)
			}
			l.jmu.Unlock()
		case msgError:
			l.cancel(remoteError(msg[1:]))
			return
		default:
			l.cancel(fmt.Errorf("%w：中继发来未知消息 %d", ErrBadRequest, msg[0]))
			return
		}
	}
}
