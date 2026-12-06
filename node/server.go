package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"slices"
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
}

// Caller 是验证通过的调用方。
type Caller struct {
	// ID 是调用方机器身份的文本形式（和 stream.Identity.ID 一样）。
	ID    string
	Pub   ed25519.PublicKey
	Grant *stream.Grant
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
	req := Request{Op: h.Op, Profile: h.Profile, Params: h.Params, Thread: h.Thread, Target: h.Target}
	if h.Deliver != nil {
		if h.Op != OpCall {
			return nil, fmt.Errorf("%w：只有 call 能带 deliver", ErrBadRequest)
		}
		if _, err := stream.ParseAddr(h.Deliver.Stream); err != nil {
			return nil, fmt.Errorf("%w：deliver 的流地址不对：%v", ErrBadRequest, err)
		}
		d := *h.Deliver
		req.Deliver = &d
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
		need = stream.RightProbe // 带 profile 只是想顺便要它的出字表现，凭证能不能调它由入口自己看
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
	grant, err := tok.Verify(addr, need, stream.VerifyOptions{Now: now(), Revoked: o.Revoked})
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
	return &ServerConn{
		conn: conn, req: req, addr: addr, id: o.Identity, timing: h.Timing && h.Op == OpCall,
		caller: Caller{ID: stream.EncodeID(pub), Pub: pub, Grant: grant},
		trans:  transcript(roleNode, challenge, h.Nonce, binding),
	}, nil
}

// Request 返回调用方的请求。
func (s *ServerConn) Request() Request { return s.req }

// Caller 返回验证过的调用方。
func (s *ServerConn) Caller() Caller { return s.caller }

// Welcome 接受请求。NotAfter 和签名由这里填。
func (s *ServerConn) Welcome(ctx context.Context, w Welcome) error {
	w.NotAfter = s.caller.Grant.NotAfter.Add(stream.DefaultSkew).Unix()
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
//
// rtt 是服务端这边量的往返：调用方收到 pong 立刻发下一个 ping，所以相邻两次 ping 的到达间隔就是一个往返
// （外加对方的处理时间），取中位数。不到两次 ping 时为 0。听的人 ping 候选中继，中继靠它知道听的人离自己多远，
// 不用信听的人自己报的数。
func (s *ServerConn) ServePing(ctx context.Context) (rtt time.Duration, err error) {
	defer s.conn.Close()
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var last time.Time
	var gaps []time.Duration
	median := func() time.Duration {
		if len(gaps) == 0 {
			return 0
		}
		slices.Sort(gaps)
		return gaps[len(gaps)/2]
	}
	for n := 0; ; n++ {
		msg, err := s.conn.Recv(ctx)
		if err != nil {
			return median(), err
		}
		switch {
		case len(msg) == 1 && msg[0] == msgEnd:
			return median(), nil
		case n >= MaxPingRounds:
			return 0, fmt.Errorf("%w：ping 超过 %d 次", ErrBadRequest, MaxPingRounds)
		case len(msg) > 0 && msg[0] == msgPing && len(msg)-1 <= maxPingPayload:
			now := time.Now()
			if !last.IsZero() {
				gaps = append(gaps, now.Sub(last))
			}
			last = now
			msg[0] = msgPong
			if err := s.conn.Send(ctx, msg); err != nil {
				return 0, err
			}
		default:
			return 0, fmt.Errorf("%w：ping 连接上只能发 ping / end", ErrBadRequest)
		}
	}
}

// Done 告诉调用方调用结束（附错误和累计用量），然后关闭连接。
func (s *ServerConn) Done(err error, usage *contract.Usage) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = sendJSON(ctx, s.conn, msgDone, doneMsg{Error: toWire(err), Usage: usage})
	cancel()
	s.conn.Close()
}

// Close 直接断开。
func (s *ServerConn) Close() error { return s.conn.Close() }
