package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

const handshakeTimeout = 10 * time.Second

// AcceptOptions 是服务端（被调的节点）的配置。
type AcceptOptions struct {
	// Identity 是本节点的机器身份；凭证必须由它签发（地址 stream.NodeAddr(Identity.PublicKey())）。
	Identity *stream.Identity
	// Revoked 查撤销名单；nil 表示不查。
	Revoked func(stream.TokenID) bool
	// Now 给测试注入时间；nil 用 time.Now。
	Now func() time.Time
	// Skew 是验凭证时允许的时钟偏差；0 用 stream.DefaultSkew。到期断开也按同一个值（见 ServerConn.Expires）。
	Skew time.Duration
}

// Caller 是验证通过的调用方。
type Caller struct {
	// ID 是调用方机器身份的文本形式（和 stream.Identity.ID 一样）。
	ID    string
	Pub   ed25519.PublicKey
	Grant *stream.Grant
	// Origin 只在 deliver 时有：字是谁的（凭证根层绑定的机器，见 stream.Grant.Origin）。
	// 等于 ID 时是本人在送；不等时 ID 是它托付的中继。名单、放行按 Origin 判断。
	Origin string
}

// ServerConn 是服务端这一侧握手通过的一条调用。
type ServerConn struct {
	conn   stream.Conn
	req    Request
	caller Caller
	addr   stream.Addr
	id     *stream.Identity
	trans  []byte // 服务端要签的握手内容
	buf    []byte
	timing bool // 调用方要 msgTiming
	skew   time.Duration

	redeliver func([]contract.Delegation) // 收到 redeliver 时调用，见 OnRedeliver
	// OnDeliver 收调用中途的 deliver 消息（换收字方），在 Recv 里同步调用。nil 时收到这种消息按格式不对断开。
	OnDeliver func([]contract.Delegation)
	deliver   []contract.Delivery // done 里带的收字方最后情况，见 SetDeliveries
}

// Accept 在 conn 上做握手：发挑战、收 hello、验凭证和身份。失败时已把原因发给对方并关闭 conn。
func Accept(ctx context.Context, conn stream.Conn, o AcceptOptions) (*ServerConn, error) {
	sc, err := accept(ctx, conn, o)
	if err != nil {
		fctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = sendJSON(fctx, conn, msgError, toWire(err))
		cancel()
		conn.Close()
		return nil, err
	}
	return sc, nil
}

func accept(ctx context.Context, conn stream.Conn, o AcceptOptions) (*ServerConn, error) {
	if o.Identity == nil {
		return nil, fmt.Errorf("node: 没有本节点身份")
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	challenge := make([]byte, challengeSize)
	if _, err := rand.Read(challenge); err != nil {
		return nil, err
	}
	if err := conn.Send(hctx, append([]byte{msgChallenge}, challenge...)); err != nil {
		return nil, err
	}
	msg, err := conn.Recv(hctx)
	if err != nil {
		return nil, err
	}
	if len(msg) == 0 || msg[0] != msgHello {
		return nil, fmt.Errorf("%w：第一条消息应是 hello", ErrBadRequest)
	}
	var h helloMsg
	if err := decodeJSON(msg[1:], &h); err != nil {
		return nil, err
	}
	if h.V != ProtoVersion {
		return nil, fmt.Errorf("%w：不支持的协议版本 %d（本节点 %d）", ErrBadRequest, h.V, ProtoVersion)
	}
	if len(h.Nonce) < 16 || len(h.Nonce) > 64 {
		return nil, fmt.Errorf("%w：随机数长度不对", ErrBadRequest)
	}
	req := Request{Op: h.Op, Profile: h.Profile, Params: h.Params, Thread: h.Thread, Target: h.Target, Deliver: h.Deliver, Via: h.Via}
	if len(h.Deliver) > MaxDeliver {
		return nil, fmt.Errorf("%w：收字方最多 %d 个", ErrBadRequest, MaxDeliver)
	}
	need := stream.RightCall
	switch h.Op {
	case OpCall:
		m, ok := contract.ParseMode(h.Mode)
		if !ok {
			return nil, fmt.Errorf("%w：未知形态 %q", ErrBadRequest, h.Mode)
		}
		req.Mode = m
	case OpDescribe:
	case OpList:
		if h.Profile != "" {
			return nil, fmt.Errorf("%w：list 不带 profile", ErrBadRequest)
		}
	case OpPing:
		need = stream.RightProbe
		if h.Profile != "" {
			return nil, fmt.Errorf("%w：ping 不带 profile", ErrBadRequest)
		}
	case OpDeliver:
		need = stream.RightDeliver
		if h.Profile != "" || len(h.Deliver) > 0 {
			return nil, fmt.Errorf("%w：deliver 不带 profile、不再往下送", ErrBadRequest)
		}
	case OpRegister:
		need = stream.RightSignal
	case OpConnect:
		need = stream.RightSignal
		if _, err := stream.ParseID(h.Target); err != nil {
			return nil, fmt.Errorf("%w：要连的节点 ID 不对", ErrBadRequest)
		}
	default:
		return nil, fmt.Errorf("%w：未知操作 %q", ErrBadRequest, h.Op)
	}
	if need == stream.RightCall && h.Op != OpList && h.Profile == "" {
		return nil, fmt.Errorf("%w：没写 profile", ErrBadRequest)
	}

	addr := stream.NodeAddr(o.Identity.PublicKey())
	tok, err := stream.ParseToken(h.Token)
	if err != nil {
		return nil, err
	}
	// 先验签名链和权限，再验身份证明：凭证不对的请求不值得做后面的事。
	skew := o.Skew
	if skew == 0 {
		skew = stream.DefaultSkew
	}
	grant, err := tok.Verify(addr, need, stream.VerifyOptions{Now: now(), Revoked: o.Revoked, Skew: skew})
	if err != nil {
		return nil, err
	}
	binding := bindingOf(conn)
	pub := ed25519.PublicKey(h.Pub)
	if !stream.VerifyHolderProof(pub, addr, transcript(roleCaller, challenge, h.Nonce, binding), h.Proof) {
		return nil, stream.ErrHolder
	}
	if grant.Holder != nil && !grant.Holder.Equal(pub) {
		return nil, fmt.Errorf("%w：凭证绑定的是另一台机器", stream.ErrHolder)
	}
	if need == stream.RightCall && h.Op != OpList && !grant.AllowsScope(h.Profile) {
		return nil, fmt.Errorf("%w：凭证不允许调 %q", stream.ErrForbidden, h.Profile)
	}
	// 牵线凭证带范围时，范围是能连的节点（机器 ID）：A 托付中继替自己推字时，把自己的牵线凭证往下分成只能连收字方的一张，
	// 中继拿它连不了别的节点，也不能拿来把自己挂上去。
	if need == stream.RightSignal && grant.Scope() != nil {
		if h.Op == OpRegister {
			return nil, fmt.Errorf("%w：限定了能连哪些节点的牵线凭证不能用来挂上来", stream.ErrForbidden)
		}
		if !grant.AllowsScope(h.Target) {
			return nil, fmt.Errorf("%w：牵线凭证不允许连这个节点", stream.ErrForbidden)
		}
	}
	caller := Caller{ID: stream.EncodeID(pub), Pub: pub, Grant: grant}
	// 推字要说清是谁的字。量往返时带了来源证明（中继替 A 量自己到收字方），同样验，收字方的名单按来源机器放行；
	// 不带的照旧只按出示方本人算（往下分的「只能量」凭证，vox token delegate），名单里没有它就过不了。
	if h.Op == OpDeliver || h.Op == OpPing && h.Via != nil && grant.Origin != nil && !grant.Origin.Equal(pub) {
		origin, err := checkOrigin(addr, tok, grant, pub, h.Via)
		if err != nil {
			return nil, err
		}
		caller.Origin = origin
	}
	return &ServerConn{
		conn: conn, req: req, addr: addr, id: o.Identity, timing: h.Timing && h.Op == OpCall, skew: skew,
		caller: caller,
		trans:  transcript(roleNode, challenge, h.Nonce, binding),
	}, nil
}

// Request 返回调用方的请求。
func (s *ServerConn) Request() Request { return s.req }

// Caller 返回验证过的调用方。
func (s *ServerConn) Caller() Caller { return s.caller }

// Expires 是这条调用该断开的时间：凭证到期再加上验证时容忍的时钟偏差（否则「刚过期、还在容忍范围内」的凭证
// 会握手成功、立刻又被断开）。
func (s *ServerConn) Expires() time.Time { return s.caller.Grant.NotAfter.Add(s.skew) }

// OnRedeliver 设置收到 redeliver（调用进行中换委托）时的处理，在 Recv 里同步调用。要在 Welcome 里报 Renews 才会收到；
// 没设时收到 redeliver 照样忽略，不断开调用。
func (s *ServerConn) OnRedeliver(fn func([]contract.Delegation)) { s.redeliver = fn }

// Welcome 接受请求。NotAfter 和签名由这里填。
func (s *ServerConn) Welcome(ctx context.Context, w Welcome) error {
	w.NotAfter = s.Expires().Unix()
	w.Proof = stream.HolderProof(s.id, s.addr, s.trans)
	return sendJSON(ctx, s.conn, msgWelcome, w)
}

// Reject 拒绝请求（握手已过、但开会话失败时用），然后关闭连接。
func (s *ServerConn) Reject(err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = sendJSON(ctx, s.conn, msgError, toWire(err))
	cancel()
	s.conn.Close()
}

// Recv 读调用方的下一条输入。输入结束时 end 为 true。
func (s *ServerConn) Recv(ctx context.Context) (f contract.Frame, end bool, err error) {
	for {
		msg, err := s.conn.Recv(ctx)
		if err != nil {
			return contract.Frame{}, false, err
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgFrame:
			f, err := stream.DecodeFrame(msg[1:])
			if err != nil {
				return contract.Frame{}, false, fmt.Errorf("%w：%v", ErrBadRequest, err)
			}
			return f, false, nil
		case msgEnd:
			return contract.Frame{}, true, nil
		case msgRedeliver:
			// 只在有收字方的调用里有意义（开始时带的，或中途用 deliver 加的，由 OnRedeliver 的处理判断）；
			// 格式不对、人数超限的忽略，不为续期失败断掉整个调用。
			var m redeliverMsg
			if s.req.Op != OpCall || s.redeliver == nil || decodeJSON(msg[1:], &m) != nil || len(m.Deliver) > MaxDeliver {
				continue
			}
			s.redeliver(m.Deliver)
		case msgDeliver:
			var d deliverMsg
			if s.OnDeliver == nil || s.req.Op != OpCall {
				return contract.Frame{}, false, fmt.Errorf("%w：这条连接不接中途换收字方", ErrBadRequest)
			}
			if err := decodeJSON(msg[1:], &d); err != nil {
				return contract.Frame{}, false, fmt.Errorf("%w：%v", ErrBadRequest, err)
			}
			if len(d.Deliver) > MaxDeliver {
				return contract.Frame{}, false, fmt.Errorf("%w：收字方最多 %d 个", ErrBadRequest, MaxDeliver)
			}
			s.OnDeliver(d.Deliver)
		default:
			return contract.Frame{}, false, fmt.Errorf("%w：调用方发来未知消息 %d", ErrBadRequest, msg[0])
		}
	}
}

// Send 回一帧输出。不可并发调用。
func (s *ServerConn) Send(ctx context.Context, f contract.Frame) error {
	var err error
	s.buf, err = sendFrame(ctx, s.conn, s.buf, f)
	return err
}

// WantsTiming 报告调用方是否要「第一个字」的时间（hello 里带了 timing）。
func (s *ServerConn) WantsTiming() bool { return s.timing }

// SendTiming 报这次调用在本机量到的时间（见 Timing）。调用方没要时什么都不发。不可和 Send 并发。
func (s *ServerConn) SendTiming(ctx context.Context, t Timing) error {
	if !s.timing {
		return nil
	}
	return sendJSON(ctx, s.conn, msgTiming, t)
}

// ServePing 处理 ping 操作：Welcome 已发出之后调用，原样回每个 ping，直到调用方发 end、断开、
// 或超过 MaxPingRounds / 握手超时；返回时连接已关闭。
func (s *ServerConn) ServePing(ctx context.Context) error {
	defer s.conn.Close()
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	for n := 0; ; n++ {
		msg, err := s.conn.Recv(ctx)
		if err != nil {
			return err
		}
		switch {
		case len(msg) == 1 && msg[0] == msgEnd:
			return nil
		case n >= MaxPingRounds:
			return fmt.Errorf("%w：ping 超过 %d 次", ErrBadRequest, MaxPingRounds)
		case len(msg) > 0 && msg[0] == msgPing && len(msg)-1 <= maxPingPayload:
			msg[0] = msgPong
			if err := s.conn.Send(ctx, msg); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w：ping 连接上只能发 ping / end", ErrBadRequest)
		}
	}
}

// SetDeliveries 记下 done 里要带给调用方的收字方最后情况（本机替它推字时）。在 Done 之前调用。
func (s *ServerConn) SetDeliveries(d []contract.Delivery) { s.deliver = d }

// Done 告诉调用方调用结束（附错误和累计用量），然后关闭连接。
func (s *ServerConn) Done(err error, usage *contract.Usage) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = sendJSON(ctx, s.conn, msgDone, doneMsg{Error: toWire(err), Usage: usage, Deliver: s.deliver})
	cancel()
	s.conn.Close()
}

// Close 直接断开。
func (s *ServerConn) Close() error { return s.conn.Close() }
