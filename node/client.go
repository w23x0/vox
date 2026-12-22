package node

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/w23x0/Vox/stream"
)

// DialOptions 是发起连接一方的配置。
type DialOptions struct {
	// Identity 是调用方机器的身份，用来签挑战。
	Identity *stream.Identity
	// Token 是节点主人签给这台机器（或它往下分出来）的凭证文本（vt1.…）。凭证里的地址决定连的是哪个节点。
	Token string
	// Server 只在 OpEnter 时用：还没有凭证，要写明连的是哪个节点（机器 ID），防止连到冒充的。
	Server string
}

// ClientCall 是发起方这一侧握手成功的一条连接。
type ClientCall struct {
	Welcome Welcome

	conn      stream.Conn
	roundTrip time.Duration
}

// HandshakeRTT 从送出 hello 量到收到 welcome，含对方验签和接入处理。
// 同一网络上的单程传输可用它的一半估算。不要把等待挑战或建连时间算进去。
func (c *ClientCall) HandshakeRTT() time.Duration { return c.roundTrip }

// Open 在 conn 上握手，发起 req。对方拒绝时返回的错误能 errors.Is 到 stream / contract / 本包的错误值，
// 或 errors.As 到 *contract.UpstreamError。失败时 conn 已关闭。
func Open(ctx context.Context, conn stream.Conn, o DialOptions, req Request) (*ClientCall, error) {
	c, err := open(ctx, conn, o, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func open(ctx context.Context, conn stream.Conn, o DialOptions, req Request) (*ClientCall, error) {
	if o.Identity == nil {
		return nil, fmt.Errorf("node: 没有本机身份")
	}
	var addr stream.Addr
	if req.Op == OpEnter {
		pub, err := stream.ParseID(o.Server)
		if err != nil {
			return nil, err
		}
		addr, o.Token = stream.NodeAddr(pub), ""
	} else {
		tok, err := stream.ParseToken(o.Token)
		if err != nil {
			return nil, err
		}
		addr = tok.Addr()
	}
	if !addr.Equal(stream.NodeAddr(addr.Owner)) {
		return nil, fmt.Errorf("%w：这张凭证不是调节点用的（地址 %s）", stream.ErrWrongStream, addr)
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	msg, err := conn.Recv(hctx)
	if err != nil {
		return nil, err
	}
	if len(msg) == 0 {
		return nil, fmt.Errorf("%w：空消息", ErrBadRequest)
	}
	if msg[0] == msgError {
		return nil, remoteErr(msg[1:])
	}
	if msg[0] != msgChallenge || len(msg) != 1+challengeSize {
		return nil, fmt.Errorf("%w：第一条消息应是挑战", ErrBadRequest)
	}
	challenge := msg[1:]
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	binding := bindingOf(conn)
	h := helloMsg{
		V: ProtoVersion, Op: req.Op, Token: o.Token, Pub: o.Identity.PublicKey(),
		Proof:  stream.HolderProof(o.Identity, addr, transcript(roleCaller, challenge, nonce, binding)),
		Params: req.Params, Nonce: nonce, Target: req.Target,
	}
	start := time.Now()
	if err := sendJSON(hctx, conn, msgHello, h); err != nil {
		return nil, err
	}
	msg, err = conn.Recv(hctx)
	rtt := time.Since(start)
	if err != nil {
		return nil, err
	}
	switch {
	case len(msg) == 0:
		return nil, fmt.Errorf("%w：空消息", ErrBadRequest)
	case msg[0] == msgError:
		return nil, remoteErr(msg[1:])
	case msg[0] != msgWelcome:
		return nil, fmt.Errorf("%w：应是 welcome，收到 %d", ErrBadRequest, msg[0])
	}
	var w Welcome
	if err := decodeJSON(msg[1:], &w); err != nil {
		return nil, err
	}
	// 对方得证明自己就是凭证里那个节点：签了这次握手（含我们的随机数和通道绑定）。
	if !stream.VerifyHolderProof(addr.Owner, addr, transcript(roleNode, challenge, nonce, binding), w.Proof) {
		return nil, fmt.Errorf("%w：对方不是凭证里的节点（或连接被人夹在中间）", stream.ErrHolder)
	}
	return &ClientCall{Welcome: w, conn: conn, roundTrip: rtt}, nil
}

func remoteErr(body []byte) error {
	var w wireError
	if err := decodeJSON(body, &w); err != nil {
		return err
	}
	return fromWire(&w)
}

// Close 断开。
func (c *ClientCall) Close() error { return c.conn.Close() }
