package node

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/stream"
)

// 常开节点的牵线：两台机器各自连得上常开节点、却不一定连得上对方（都在 NAT 后面），
// 常开节点替它们转交 WebRTC 的 offer / answer，之后两台机器点对点直连，模型调用不再经过它。
//
//	被调的节点 B  ──register──▶  常开节点 S  ◀──connect(target=B)──  调用方 A
//	              ◀─offer(from A)─             ◀─────offer─────
//	              ──answer──────▶              ──────answer───▶
//
// 牵线本身不传任何帧，SDP 对常开节点是透明的字节；它要是偷换 SDP 想夹在中间，点对点连上之后
// 调用握手里的通道绑定（双方 DTLS 指纹）会对不上，调用方直接拒绝。所以常开节点只需要被信任
// 「会帮忙转」，不需要被信任「不偷看」。
//
// 谁能挂上来、谁能来连，都由常开节点主人签的 RightSignal 凭证决定；挂上来的身份就是握手里证明过的
// 机器身份，没法冒充别的节点。

// SignalTimeout 是一次牵线（转交 offer、等 answer）的上限。
const SignalTimeout = 20 * time.Second

// MaxSDP 是一份 SDP 的大小上限。
const MaxSDP = 64 << 10

type signalMsg struct {
	Type    string `json:"type"` // offer | answer | error | ping
	ID      string `json:"id,omitempty"`
	From    string `json:"from,omitempty"`
	SDP     []byte `json:"sdp,omitempty"`
	Message string `json:"message,omitempty"`
}

// Rendezvous 是常开节点的牵线服务。零值不可用，用 NewRendezvous。
type Rendezvous struct {
	opts AcceptOptions

	mu     sync.Mutex
	nodes  map[string]*registration
	active map[*ServerConn]context.CancelFunc
	seq    atomic.Uint64
}

type registration struct {
	sc      *ServerConn
	sendM   sync.Mutex
	pending sync.Map      // id → chan signalMsg
	ready   chan struct{} // 注册应答写完后才可在同一连接上转交 offer
	done    chan struct{}
}

// NewRendezvous 创建牵线服务。o.Identity 是常开节点自己的身份（凭证由它签）。
func NewRendezvous(o AcceptOptions) *Rendezvous {
	return &Rendezvous{opts: o, nodes: map[string]*registration{}, active: make(map[*ServerConn]context.CancelFunc)}
}

// Online 报告某个节点现在是否挂在这里。
func (r *Rendezvous) Online(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.nodes[id]
	return ok
}

// Recheck 复查仍在登记或交换连接信息的双方。已建立的直连具有独立的数据权限，
// 不再经过牵线服务；要停止内容分发，应撤销对应的数据或协商凭证。
func (r *Rendezvous) Recheck() int {
	r.mu.Lock()
	calls := make(map[*ServerConn]context.CancelFunc, len(r.active))
	for sc, cut := range r.active {
		calls[sc] = cut
	}
	r.mu.Unlock()
	n := 0
	for sc, cut := range calls {
		if r.revoked(sc) {
			cut()
			n++
		}
	}
	return n
}

func (r *Rendezvous) revoked(sc *ServerConn) bool {
	if r.opts.Revoked != nil {
		for _, id := range sc.Caller().Grant.IDs {
			if r.opts.Revoked(id) {
				return true
			}
		}
	}
	return false
}

// Serve 处理一条连接（register 或 connect），返回时连接已关闭。
func (r *Rendezvous) Serve(ctx context.Context, conn stream.Conn) error {
	sc, err := Accept(ctx, conn, r.opts)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, sc.ExpiresAt())
	r.mu.Lock()
	r.active[sc] = cancel
	r.mu.Unlock()
	defer func() { cancel(); r.mu.Lock(); delete(r.active, sc); r.mu.Unlock() }()
	if r.revoked(sc) {
		sc.Reject(stream.ErrRevoked)
		return stream.ErrRevoked
	}
	switch sc.Request().Op {
	case OpRegister:
		return r.register(ctx, sc)
	case OpConnect:
		return r.connect(ctx, sc)
	default:
		sc.Reject(fmt.Errorf("%w：牵线入口只接 register / connect", ErrBadRequest))
		return ErrBadRequest
	}
}

func (r *Rendezvous) register(ctx context.Context, sc *ServerConn) error {
	id := sc.Caller().ID
	// Accept 已核验身份和凭证。客户端可能在 Welcome 返回之前就收到
	// 应答并发起连接，因此先登记，再在全局锁外写应答。
	reg := &registration{sc: sc, ready: make(chan struct{}), done: make(chan struct{})}
	r.mu.Lock()
	old := r.nodes[id]
	r.nodes[id] = reg // 同一台机器重新挂上来（比如网络切换）：新的顶替旧的
	r.mu.Unlock()
	if old != nil {
		old.sc.Close()
	}
	defer func() {
		r.mu.Lock()
		if r.nodes[id] == reg {
			delete(r.nodes, id)
		}
		r.mu.Unlock()
		close(reg.done)
		sc.Close()
	}()
	if err := sc.Welcome(ctx, Welcome{}); err != nil {
		return err
	}
	close(reg.ready)
	for {
		msg, err := sc.conn.Recv(ctx)
		if err != nil {
			return nil
		}
		if len(msg) == 0 || msg[0] != msgSignal {
			return fmt.Errorf("%w：挂着的节点发来未知消息", ErrBadRequest)
		}
		var m signalMsg
		if err := decodeJSON(msg[1:], &m); err != nil {
			return err
		}
		switch m.Type {
		case "ping":
		case "answer", "error":
			if ch, ok := reg.pending.LoadAndDelete(m.ID); ok {
				ch.(chan signalMsg) <- m
			}
		default:
			return fmt.Errorf("%w：未知牵线消息 %q", ErrBadRequest, m.Type)
		}
	}
}

func (r *Rendezvous) connect(ctx context.Context, sc *ServerConn) error {
	defer sc.Close()
	target := sc.Request().Target
	ctx, cancel := context.WithTimeout(ctx, SignalTimeout)
	defer cancel()
	r.mu.Lock()
	reg := r.nodes[target]
	r.mu.Unlock()
	if reg == nil {
		sc.Reject(ErrOffline)
		return ErrOffline
	}
	select {
	case <-reg.ready:
	case <-reg.done:
		sc.Reject(ErrOffline)
		return ErrOffline
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := sc.Welcome(ctx, Welcome{}); err != nil {
		return err
	}
	msg, err := sc.conn.Recv(ctx)
	if err != nil {
		return err
	}
	var offer signalMsg
	if len(msg) == 0 || msg[0] != msgSignal || decodeJSON(msg[1:], &offer) != nil || offer.Type != "offer" || len(offer.SDP) == 0 || len(offer.SDP) > MaxSDP {
		sc.Reject(fmt.Errorf("%w：应是 offer", ErrBadRequest))
		return ErrBadRequest
	}
	id := strconv.FormatUint(r.seq.Add(1), 10)
	ch := make(chan signalMsg, 1)
	reg.pending.Store(id, ch)
	defer reg.pending.Delete(id)
	reg.sendM.Lock()
	err = sendJSON(ctx, reg.sc.conn, msgSignal, signalMsg{Type: "offer", ID: id, From: sc.Caller().ID, SDP: offer.SDP})
	reg.sendM.Unlock()
	if err != nil {
		sc.Reject(ErrOffline)
		return err
	}
	select {
	case ans := <-ch:
		if ans.Type == "error" {
			err := fmt.Errorf("%w：%s", ErrDenied, ans.Message)
			sc.Reject(err)
			return err
		}
		if len(ans.SDP) == 0 || len(ans.SDP) > MaxSDP {
			sc.Reject(fmt.Errorf("%w：对方的 answer 不对", ErrRemote))
			return ErrRemote
		}
		return sendJSON(ctx, sc.conn, msgSignal, signalMsg{Type: "answer", SDP: ans.SDP})
	case <-reg.done:
		sc.Reject(ErrOffline)
		return ErrOffline
	case <-ctx.Done():
		sc.Reject(fmt.Errorf("%w：对方没有及时回应", ErrOffline))
		return ctx.Err()
	}
}

// OfferHandler 是被调节点处理一个 offer 的函数：from 是调用方的机器 ID（常开节点验证过的），
// 返回 answer。返回错误则这次牵线失败，错误说明会转告调用方。
type OfferHandler func(ctx context.Context, from string, offer []byte) (answer []byte, err error)

// Register 把本机挂到常开节点上等人来连，直到 conn 断开或 ctx 取消。每个 offer 在自己的 goroutine 里处理。
// 握手成功后 registered（可为 nil）被调用一次。
func Register(ctx context.Context, conn stream.Conn, o DialOptions, handle OfferHandler, registered func()) error {
	c, err := Open(ctx, conn, o, Request{Op: OpRegister})
	if err != nil {
		return err
	}
	defer conn.Close()
	if registered != nil {
		registered()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var sendM sync.Mutex
	send := func(m signalMsg) error {
		sendM.Lock()
		defer sendM.Unlock()
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return sendJSON(sctx, c.conn, msgSignal, m)
	}
	// 隔一会儿发个 ping：家里路由器的 NAT 会把长时间没动静的连接悄悄断掉。
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if send(signalMsg{Type: "ping"}) != nil {
					conn.Close()
					return
				}
			}
		}
	}()
	for {
		msg, err := c.conn.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w：%v", ErrClosed, err)
		}
		if len(msg) == 0 {
			continue
		}
		if msg[0] == msgError {
			return remoteErr(msg[1:])
		}
		var m signalMsg
		if msg[0] != msgSignal || decodeJSON(msg[1:], &m) != nil || m.Type != "offer" || len(m.SDP) > MaxSDP {
			continue // 常开节点不该发别的；不认识的忽略，不为它断开
		}
		go func(m signalMsg) {
			hctx, cancel := context.WithTimeout(ctx, SignalTimeout)
			defer cancel()
			ans, err := handle(hctx, m.From, m.SDP)
			if err != nil {
				_ = send(signalMsg{Type: "error", ID: m.ID, Message: err.Error()})
				return
			}
			_ = send(signalMsg{Type: "answer", ID: m.ID, SDP: ans})
		}(m)
	}
}

// Connect 经常开节点把 offer 交给 target，返回它的 answer。conn 用完即关。
func Connect(ctx context.Context, conn stream.Conn, o DialOptions, target string, offer []byte) ([]byte, error) {
	if len(offer) > MaxSDP {
		return nil, errors.New("node: offer 太大")
	}
	ctx, cancel := context.WithTimeout(ctx, SignalTimeout)
	defer cancel()
	c, err := Open(ctx, conn, o, Request{Op: OpConnect, Target: target})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := sendJSON(ctx, c.conn, msgSignal, signalMsg{Type: "offer", SDP: offer}); err != nil {
		return nil, err
	}
	msg, err := c.conn.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrClosed, err)
	}
	switch {
	case len(msg) > 0 && msg[0] == msgError:
		return nil, remoteErr(msg[1:])
	case len(msg) == 0 || msg[0] != msgSignal:
		return nil, fmt.Errorf("%w：应是 answer", ErrBadRequest)
	}
	var m signalMsg
	if err := decodeJSON(msg[1:], &m); err != nil || m.Type != "answer" || len(m.SDP) == 0 {
		return nil, fmt.Errorf("%w：应是 answer", ErrBadRequest)
	}
	return m.SDP, nil
}
