package node

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// DialOptions 是调用方的配置。
type DialOptions struct {
	// Identity 是调用方机器的身份，用来签挑战。
	Identity *stream.Identity
	// Token 是节点主人签给这台机器（或它往下分出来）的凭证文本（vt1.…）。凭证里的地址决定连的是哪个节点。
	Token string
}

// ClientCall 是调用方这一侧握手成功的一次调用。
type ClientCall struct {
	Welcome Welcome

	conn  stream.Conn
	sendM sync.Mutex
	buf   []byte
	ended bool // 已发过 end（sendM 保护）

	done    bool
	result  error
	usage   *contract.Usage
	deliver []contract.Delivery

	timingM sync.Mutex
	timing  *Timing
}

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
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		return nil, err
	}
	addr := tok.Addr()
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
		Proof:   stream.HolderProof(o.Identity, addr, transcript(roleCaller, challenge, nonce, binding)),
		Profile: req.Profile, Params: req.Params, Thread: req.Thread, Nonce: nonce, Target: req.Target,
		Deliver: req.Deliver, Via: req.Via,
	}
	if req.Op == OpCall {
		h.Mode = req.Mode.String()
		h.Timing = true
	}
	if err := sendJSON(hctx, conn, msgHello, h); err != nil {
		return nil, err
	}
	msg, err = conn.Recv(hctx)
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
	return &ClientCall{Welcome: w, conn: conn}, nil
}

func remoteErr(body []byte) error {
	var w wireError
	if err := decodeJSON(body, &w); err != nil {
		return err
	}
	return fromWire(&w)
}

// Send 送一帧输入。可以和 Recv 并发，但 Send 之间不可并发。
func (c *ClientCall) Send(ctx context.Context, f contract.Frame) error {
	c.sendM.Lock()
	defer c.sendM.Unlock()
	var err error
	c.buf, err = sendFrame(ctx, c.conn, c.buf, f)
	return err
}

// End 声明输入结束。
func (c *ClientCall) End(ctx context.Context) error {
	c.sendM.Lock()
	defer c.sendM.Unlock()
	c.ended = true
	return c.conn.Send(ctx, []byte{msgEnd})
}

// Redeliver 在调用进行中换上新的委托（见包注释的 redeliver）。只在 Welcome.Renews 时可用。
func (c *ClientCall) Redeliver(ctx context.Context, ds []contract.Delegation) error {
	if !c.Welcome.Renews {
		return fmt.Errorf("%w：对方节点不接受中途换委托", ErrBadRequest)
	}
	b, err := json.Marshal(redeliverMsg{Deliver: ds})
	if err != nil {
		return err
	}
	c.sendM.Lock()
	defer c.sendM.Unlock()
	return c.conn.Send(ctx, append([]byte{msgRedeliver}, b...))
}

// Recv 读下一帧输出。调用结束时返回 io.EOF，结果见 Result。不可并发调用。
func (c *ClientCall) Recv(ctx context.Context) (contract.Frame, error) {
	if c.done {
		return contract.Frame{}, io.EOF
	}
	for {
		msg, err := c.conn.Recv(ctx)
		if err != nil {
			if ctx.Err() == nil {
				// 对端没发 done 就断了。
				c.done, c.result = true, fmt.Errorf("%w：%v", ErrClosed, err)
				return contract.Frame{}, io.EOF
			}
			return contract.Frame{}, err
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgFrame:
			return stream.DecodeFrame(msg[1:])
		case msgTiming:
			var t Timing
			if err := decodeJSON(msg[1:], &t); err == nil && t.FirstTextUS > 0 {
				c.timingM.Lock()
				if c.timing == nil {
					c.timing = &t
				}
				c.timingM.Unlock()
			}
			continue
		case msgDone:
			var d doneMsg
			if err := decodeJSON(msg[1:], &d); err != nil {
				c.done, c.result = true, err
			} else {
				c.done, c.result, c.usage, c.deliver = true, fromWire(d.Error), d.Usage, d.Deliver
			}
			c.conn.Close()
			return contract.Frame{}, io.EOF
		case msgError:
			c.done, c.result = true, remoteErr(msg[1:])
			c.conn.Close()
			return contract.Frame{}, io.EOF
		default:
			return contract.Frame{}, fmt.Errorf("%w：节点发来未知消息 %d", ErrBadRequest, msg[0])
		}
	}
}

// Result 返回调用结束的原因和对方报的累计用量；Recv 返回 io.EOF 之后才有意义。
func (c *ClientCall) Result() (*contract.Usage, error) { return c.usage, c.result }

// Deliveries 是对方在 done 里报的每个收字方最后的情况（对方替本机推字时）；Recv 返回 io.EOF 之后才有意义。
func (c *ClientCall) Deliveries() []contract.Delivery { return c.deliver }

// UpdateDeliver 在调用进行中把收字方换成 ds（整组，见包注释）。对方不认（welcome 没带 updates）时返回
// contract.ErrUnsupported，什么都不发。可以和 Send 并发。
func (c *ClientCall) UpdateDeliver(ctx context.Context, ds []contract.Delegation) error {
	if !c.Welcome.Updates {
		return fmt.Errorf("%w：对方节点不支持中途换收字方", contract.ErrUnsupported)
	}
	if len(ds) > MaxDeliver {
		return fmt.Errorf("%w：收字方最多 %d 个", ErrBadRequest, MaxDeliver)
	}
	if ds == nil {
		ds = []contract.Delegation{}
	}
	c.sendM.Lock()
	defer c.sendM.Unlock()
	return sendJSON(ctx, c.conn, msgDeliver, deliverMsg{Deliver: ds})
}

// FirstText 返回对方报的「它收到第一帧输入 → 它的模型出第一个字」；对方还没报（或是不报的老版本）时 ok 为 false。
// 可以和 Recv 并发调用。
func (c *ClientCall) FirstText() (d time.Duration, ok bool) {
	c.timingM.Lock()
	defer c.timingM.Unlock()
	if c.timing == nil {
		return 0, false
	}
	return time.Duration(c.timing.FirstTextUS) * time.Microsecond, true
}

// Close 断开（对方随之取消会话）。
func (c *ClientCall) Close() error { return c.conn.Close() }

// Describe 问节点某个 profile 的能力声明（不开会话）。
func Describe(ctx context.Context, conn stream.Conn, o DialOptions, profile string) (Welcome, error) {
	c, err := Open(ctx, conn, o, Request{Op: OpDescribe, Profile: profile})
	if err != nil {
		return Welcome{}, err
	}
	c.Close()
	return c.Welcome, nil
}

// List 问对方：这张凭证能调哪些 profile（不开会话）。对方是不认 list 的旧版本时回 ErrBadRequest。
func List(ctx context.Context, conn stream.Conn, o DialOptions) ([]Profile, error) {
	c, err := Open(ctx, conn, o, Request{Op: OpList})
	if err != nil {
		return nil, err
	}
	c.Close()
	return c.Welcome.Profiles, nil
}

// PingResult 是一次 ping 的结果：每一轮的往返时间。
type PingResult struct {
	RTTs []time.Duration
}

// Min 是最小往返：最接近线路本身（不含排队）的那个。
func (r PingResult) Min() time.Duration {
	if len(r.RTTs) == 0 {
		return 0
	}
	return slices.Min(r.RTTs)
}

// Median 是往返的中位数：比最小值更像实际用起来的样子。
func (r PingResult) Median() time.Duration {
	if len(r.RTTs) == 0 {
		return 0
	}
	s := slices.Sorted(slices.Values(r.RTTs))
	return s[len(s)/2]
}

// Ping 在 conn 上握手（op ping，凭证要 RightProbe），量 rounds 次往返，然后断开。
// 握手那一来一回不算：它包含对方验凭证、签名的时间。对方是不认 ping 的旧版本时回 ErrBadRequest。
func Ping(ctx context.Context, conn stream.Conn, o DialOptions, rounds int) (PingResult, error) {
	r, _, err := PingWith(ctx, conn, o, rounds, Request{})
	return r, err
}

// PingWith 同 Ping，请求里可以多带两样：Deliver（请对方先量它到这些收字方的往返，结果在返回的 Welcome.Down）、
// Via（出示的是别人往下分给本机的送字凭证时的来源证明）。
func PingWith(ctx context.Context, conn stream.Conn, o DialOptions, rounds int, extra Request) (PingResult, Welcome, error) {
	if rounds <= 0 || rounds > MaxPingRounds {
		conn.Close()
		return PingResult{}, Welcome{}, fmt.Errorf("node: ping 次数要在 1 到 %d 之间", MaxPingRounds)
	}
	c, err := Open(ctx, conn, o, Request{Op: OpPing, Deliver: extra.Deliver, Via: extra.Via})
	if err != nil {
		return PingResult{}, Welcome{}, err
	}
	res, err := pingRounds(ctx, c, rounds)
	return res, c.Welcome, err
}

func pingRounds(ctx context.Context, c *ClientCall, rounds int) (PingResult, error) {
	defer c.conn.Close()
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var res PingResult
	msg := make([]byte, 1+8)
	for i := range rounds {
		msg[0] = msgPing
		binary.BigEndian.PutUint64(msg[1:], uint64(i))
		start := time.Now()
		if err := c.conn.Send(ctx, msg); err != nil {
			return res, err
		}
		got, err := c.conn.Recv(ctx)
		if err != nil {
			return res, err
		}
		if len(got) != len(msg) || got[0] != msgPong || binary.BigEndian.Uint64(got[1:]) != uint64(i) {
			if len(got) > 0 && got[0] == msgError {
				return res, remoteErr(got[1:])
			}
			return res, fmt.Errorf("%w：pong 对不上", ErrBadRequest)
		}
		res.RTTs = append(res.RTTs, time.Since(start))
	}
	_ = c.conn.Send(ctx, []byte{msgEnd})
	return res, nil
}
