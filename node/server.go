package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"time"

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

// Caller 是验证通过的对方机器。
type Caller struct {
	// ID 是调用方机器身份的文本形式（和 stream.Identity.ID 一样）。
	ID  string
	Pub ed25519.PublicKey
	// Grant 是它出示的凭证。OpEnter 时还没有，为 nil。
	Grant *stream.Grant
}

// ServerConn 是服务端这一侧握手通过的一条连接。
type ServerConn struct {
	conn   stream.Conn
	req    Request
	caller Caller
	addr   stream.Addr
	id     *stream.Identity
	trans  []byte // 服务端要签的握手内容
	// 没有凭证的进入请求最迟到这时。比客户端的握手期限短，让它收得到原因。
	enterBy time.Time
}

const enterTimeout = 8 * time.Second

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
	req := Request{Op: h.Op, Params: h.Params, Target: h.Target}
	var need stream.Rights
	switch h.Op {
	case OpTalk:
		need = stream.RightTalk
	case OpCaption, OpTranslate, OpPlan, OpSession, OpFlow:
		need = map[string]stream.Rights{OpCaption: stream.RightCaption, OpTranslate: stream.RightTranslate, OpPlan: stream.RightSession, OpSession: stream.RightSession, OpFlow: stream.RightFlow}[h.Op]
		if h.Target != "" || len(h.Params) != 0 {
			return nil, fmt.Errorf("%w：协作的收发范围由凭证指定", ErrBadRequest)
		}
	case OpEnter:
		if h.Token != "" || h.Target != "" || len(h.Params) == 0 || len(h.Params) > MaxCredential {
			return nil, fmt.Errorf("%w：进入请求格式不对", ErrBadRequest)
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

	addr := stream.NodeAddr(o.Identity.PublicKey())
	// 先验签名链和权限，再验身份证明：凭证不对的请求不值得做后面的事。
	at := now()
	var grant *stream.Grant
	if h.Op != OpEnter {
		if grant, err = verifyGrant(h, need, addr, at, o.Revoked); err != nil {
			return nil, err
		}
	}
	binding := bindingOf(conn)
	pub := ed25519.PublicKey(h.Pub)
	if !stream.VerifyHolderProof(pub, addr, transcript(roleCaller, challenge, h.Nonce, binding), h.Proof) {
		return nil, stream.ErrHolder
	}
	if grant != nil && grant.Holder != nil && !grant.Holder.Equal(pub) {
		return nil, fmt.Errorf("%w：凭证绑定的是另一台机器", stream.ErrHolder)
	}
	return &ServerConn{
		conn: conn, req: req, addr: addr, id: o.Identity, enterBy: at.Add(enterTimeout),
		caller: Caller{ID: stream.EncodeID(pub), Pub: pub, Grant: grant},
		trans:  transcript(roleNode, challenge, h.Nonce, binding),
	}, nil
}

func verifyGrant(h helloMsg, need stream.Rights, addr stream.Addr, at time.Time, revoked func(stream.TokenID) bool) (*stream.Grant, error) {
	tok, err := stream.ParseToken(h.Token)
	if err != nil {
		return nil, err
	}
	grant, err := tok.Verify(addr, need, stream.VerifyOptions{Now: at, Revoked: revoked})
	if err != nil {
		return nil, err
	}
	if h.Op == OpTalk {
		return grant, nil
	}
	if scoped(h.Op) && (!tok.Sealed() || len(grant.IDs) != 1 || grant.Holder == nil) {
		return nil, fmt.Errorf("%w：协作凭证须由服务端直接签发、绑定机器并封口", stream.ErrForbidden)
	}
	// 由本机签发、本机执行，到期即停，无需为另一台机器预留时钟偏差。
	if !at.Before(grant.NotAfter) {
		return nil, stream.ErrExpired
	}
	if at.Before(grant.NotBefore) {
		return nil, stream.ErrNotYetValid
	}
	return grant, nil
}

// Request 返回调用方的请求。
func (s *ServerConn) Request() Request { return s.req }

// Caller 返回验证过的调用方。
func (s *ServerConn) Caller() Caller { return s.caller }

func scoped(op string) bool {
	return op == OpCaption || op == OpTranslate || op == OpPlan || op == OpSession || op == OpFlow
}

// ExpiresAt 是本次连接的截止时间。协作与牵线凭证严格到期，talk 沿用握手的时钟容差。
func (s *ServerConn) ExpiresAt() time.Time {
	if s.caller.Grant == nil {
		return s.enterBy
	}
	if s.req.Op != OpTalk {
		return s.caller.Grant.NotAfter
	}
	return s.caller.Grant.NotAfter.Add(stream.DefaultSkew)
}

// Welcome 接受请求。NotAfter 和签名由这里填。
func (s *ServerConn) Welcome(ctx context.Context, w Welcome) error {
	w.NotAfter = s.ExpiresAt().Unix()
	w.Proof = stream.HolderProof(s.id, s.addr, s.trans)
	return sendJSON(ctx, s.conn, msgWelcome, w)
}

// Reject 拒绝请求（握手已过、但接不下来时用），然后关闭连接。
func (s *ServerConn) Reject(err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = sendJSON(ctx, s.conn, msgError, toWire(err))
	cancel()
	s.conn.Close()
}

// Close 直接断开。
func (s *ServerConn) Close() error { return s.conn.Close() }
