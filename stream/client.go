package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/contract"
)

// ErrNoKey：流是加密的，但既没给密钥、也没给能收密钥的机器身份。
var ErrNoKey = errors.New("stream: 加密流需要密钥或机器身份")

// Welcome 是服务端在握手时告诉客户端的实际授权。
type Welcome struct {
	Rights   string
	Kinds    []contract.Kind // nil 表示不限
	NotAfter time.Time
	Sealed   bool
}

func remoteError(body []byte) error {
	var e errorMsg
	if json.Unmarshal(body, &e) != nil {
		return &RemoteError{Code: "error", Message: "无法解析的错误"}
	}
	return &RemoteError{Code: e.Code, Message: e.Message}
}

// clientHello 跑客户端这一侧的握手：收 challenge、发 hello、收 welcome（或错误）。
// id 非空时附上身份证明；withKEM 时一并带上收密钥用的后量子公钥。
func clientHello(ctx context.Context, conn Conn, addr Addr, token, role string, kinds []contract.Kind, id *Identity, withKEM, sealed bool) (Welcome, error) {
	msg, err := conn.Recv(ctx)
	if err != nil {
		return Welcome{}, err
	}
	if len(msg) > 0 && msg[0] == msgError {
		return Welcome{}, remoteError(msg[1:])
	}
	if len(msg) != 1+challengeSize || msg[0] != msgChallenge {
		return Welcome{}, fmt.Errorf("%w：第一条消息应是 challenge", ErrBadRequest)
	}
	challenge := msg[1:]
	h := helloMsg{V: protoVersion, Addr: addr.String(), Token: token, Role: role, Kinds: kindNames(kinds), Sealed: sealed}
	if id != nil {
		var kem []byte
		if withKEM {
			if kem, err = id.KEMPublicKey(); err != nil {
				return Welcome{}, err
			}
		}
		h.ID = makeIDProof(id, addr, challenge, kem)
	}
	if err := sendJSON(ctx, conn, msgHello, h); err != nil {
		return Welcome{}, err
	}
	msg, err = conn.Recv(ctx)
	if err != nil {
		return Welcome{}, err
	}
	if len(msg) == 0 {
		return Welcome{}, ErrBadRequest
	}
	switch msg[0] {
	case msgError:
		return Welcome{}, remoteError(msg[1:])
	case msgWelcome:
	default:
		return Welcome{}, fmt.Errorf("%w：应是 welcome，收到 %d", ErrBadRequest, msg[0])
	}
	var w welcomeMsg
	if err := decodeJSON(msg[1:], &w); err != nil {
		return Welcome{}, err
	}
	ks, err := parseKinds(w.Kinds)
	if err != nil {
		return Welcome{}, err
	}
	return Welcome{Rights: w.Rights, Kinds: ks, NotAfter: time.Unix(w.NotAfter, 0), Sealed: w.Sealed}, nil
}

// SubscribeOptions 是 Subscribe 的配置。
type SubscribeOptions struct {
	// Token：凭证（vt1. 开头的字符串）。流地址从凭证里取。
	Token string
	// Kinds：只要这些 Kind；空表示凭证允许的全部。
	Kinds []contract.Kind
	// Identity：本机身份。凭证绑定了持有者时必须给；加密流里给了它，所有者会把密钥包给这台机器。
	Identity *Identity
	// Key：事先拿到的流密钥（比如分享链接里带的）。
	Key *Key
	// Buffer：C() 的缓冲大小，零值 256。
	Buffer int
	// OnKey：拿到（所有者包给本机的）新密钥时调用，在读循环里同步调用，不能阻塞。
	// 替所有者往加密流里写内容的机器（调模型的中继）靠它拿到当前密钥和之后换的新密钥。
	OnKey func(Key)
}

// 等新纪元密钥时最多缓多少帧、缓多久。密钥帧和音频走不同队列，新纪元的音频可能先到一点点。
const (
	pendingMax = 128
	pendingAge = 3 * time.Second
)

// Subscription 是一个订阅。
type Subscription struct {
	Welcome Welcome

	addr   Addr
	conn   Conn
	id     *Identity
	onKey  func(Key)
	opener *Opener
	c      chan contract.Frame
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	err    error

	dropped atomic.Uint64
	pending []pendingFrame
	maxEp   uint32
	hasKey  bool
}

type pendingFrame struct {
	f  contract.Frame
	at time.Time
}

// Subscribe 在 conn 上订阅一个流。conn 归 Subscription 所有，Close 时关闭。
func Subscribe(ctx context.Context, conn Conn, o SubscribeOptions) (*Subscription, error) {
	tok, err := ParseToken(o.Token)
	if err != nil {
		conn.Close()
		return nil, err
	}
	addr := tok.Addr()
	hctx, hcancel := context.WithTimeout(ctx, handshakeTimeout)
	defer hcancel()
	w, err := clientHello(hctx, conn, addr, o.Token, roleSubscribe, o.Kinds, o.Identity, o.Identity != nil && o.Key == nil, false)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if w.Sealed && o.Key == nil && o.Identity == nil {
		conn.Close()
		return nil, ErrNoKey
	}
	if o.Buffer <= 0 {
		o.Buffer = 256
	}
	s := &Subscription{Welcome: w, addr: addr, conn: conn, id: o.Identity, onKey: o.OnKey, opener: NewOpener(addr),
		c: make(chan contract.Frame, o.Buffer), done: make(chan struct{})}
	if o.Key != nil {
		s.opener.AddKey(*o.Key)
		s.maxEp, s.hasKey = o.Key.Epoch, true
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	go s.run()
	return s, nil
}

// C 返回收到的帧（已解密）。订阅结束时关闭，原因见 Err。
func (s *Subscription) C() <-chan contract.Frame { return s.c }

// Err 返回订阅结束的原因；正常关闭为 nil。C 关闭之后才有意义。
func (s *Subscription) Err() error {
	<-s.done
	return s.err
}

// Dropped 返回解不开、被拒绝或等密钥超时而丢掉的帧数。
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Close 结束订阅。
func (s *Subscription) Close() error {
	s.cancel()
	err := s.conn.Close()
	<-s.done
	return err
}

func (s *Subscription) run() {
	defer close(s.done)
	defer close(s.c)
	for {
		msg, err := s.conn.Recv(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				s.err = err
			}
			return
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgFrame:
			f, err := decodeFrame(msg[1:])
			if err != nil {
				s.dropped.Add(1)
				continue
			}
			if !s.handle(f) {
				return
			}
		case msgError:
			s.err = remoteError(msg[1:])
			return
		default:
			s.err = fmt.Errorf("%w：服务端发来未知消息 %d", ErrBadRequest, msg[0])
			return
		}
	}
}

// handle 处理一帧，返回 false 表示订阅已被关闭。
func (s *Subscription) handle(f contract.Frame) bool {
	if f.IsControl(ctlKey) {
		s.takeKey(f)
		return s.flush()
	}
	if !s.Welcome.Sealed {
		return s.deliver(f)
	}
	if f.Codec != CodecSealed {
		s.dropped.Add(1) // 加密流里的明文帧：中继或别人塞进来的，不收
		return true
	}
	out, err := s.opener.Open(f)
	switch {
	case err == nil:
		if !s.flush() {
			return false
		}
		return s.deliver(out)
	case errors.Is(err, ErrUnknownEpoch) && s.future(f):
		s.pending = append(s.pending, pendingFrame{f, time.Now()})
		if len(s.pending) > pendingMax {
			s.pending = s.pending[1:]
			s.dropped.Add(1)
		}
		return true
	default:
		s.dropped.Add(1)
		return true
	}
}

// future 报告 f 是否属于还没拿到密钥的新纪元（值得等一等）。
func (s *Subscription) future(f contract.Frame) bool {
	if len(f.Data) < 5 {
		return false
	}
	return !s.hasKey || binary.BigEndian.Uint32(f.Data[1:5]) > s.maxEp
}

func (s *Subscription) takeKey(f contract.Frame) {
	if s.id == nil || len(f.Data) < 32 || !bytes.Equal(s.id.PublicKey(), f.Data[:32]) {
		return
	}
	k, err := s.id.UnwrapKey(s.addr, f.Data[32:])
	if err != nil {
		s.dropped.Add(1)
		return
	}
	s.opener.AddKey(k)
	if !s.hasKey || k.Epoch > s.maxEp {
		s.maxEp, s.hasKey = k.Epoch, true
		// 留上一纪元：换密钥那一刻还在路上的旧帧仍能解开。
		if k.Epoch > 1 {
			s.opener.DropKeysBefore(k.Epoch - 1)
		}
		if s.onKey != nil {
			s.onKey(k)
		}
	}
}

// flush 把等到密钥的帧交出去，丢掉等太久的。
func (s *Subscription) flush() bool {
	if len(s.pending) == 0 {
		return true
	}
	now := time.Now()
	var keep []pendingFrame
	for _, p := range s.pending {
		out, err := s.opener.Open(p.f)
		switch {
		case err == nil:
			if !s.deliver(out) {
				return false
			}
		case errors.Is(err, ErrUnknownEpoch) && now.Sub(p.at) < pendingAge:
			keep = append(keep, p)
		default:
			s.dropped.Add(1)
		}
	}
	s.pending = keep
	return true
}

func (s *Subscription) deliver(f contract.Frame) bool {
	select {
	case s.c <- f:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// UplinkOptions 是 Uplink 的配置。
type UplinkOptions struct {
	// Token：带发布权限的凭证。
	Token string
	// Identity：本机身份。凭证绑定了持有者时必须给。
	Identity *Identity
	// Key：往加密流里发时用的流密钥。加密流没有它就发不了（服务端拒收明文）。
	Key *Key
	// AwaitKey：加密流、密钥稍后才有（SetKey）。握手照常按加密流做；拿到密钥之前 Put 返回 ErrNoKey。
	AwaitKey bool
}

// Uplink 是往别人托管的流里发帧的连接（比如往房间流里发自己的声音、往中继上的流里发内容）。
type Uplink struct {
	Welcome Welcome

	conn   Conn
	addr   Addr
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu     sync.Mutex
	sealed bool
	sealer *Sealer
	seq    map[contract.Kind]uint64
	buf    []byte
}

// Dial 风格的构造：在 conn 上握手成发布方。conn 归 Uplink 所有。
func NewUplink(ctx context.Context, conn Conn, o UplinkOptions) (*Uplink, error) {
	tok, err := ParseToken(o.Token)
	if err != nil {
		conn.Close()
		return nil, err
	}
	addr := tok.Addr()
	hctx, hcancel := context.WithTimeout(ctx, handshakeTimeout)
	defer hcancel()
	w, err := clientHello(hctx, conn, addr, o.Token, rolePublish, nil, o.Identity, false, o.Key != nil || o.AwaitKey)
	if err != nil {
		conn.Close()
		return nil, err
	}
	u := &Uplink{Welcome: w, conn: conn, addr: addr, sealed: w.Sealed || o.Key != nil || o.AwaitKey, seq: map[contract.Kind]uint64{}}
	if w.Sealed && o.Key == nil && !o.AwaitKey {
		conn.Close()
		return nil, ErrNoKey
	}
	if o.Key != nil {
		if u.sealer, err = NewSealer(addr, *o.Key); err != nil {
			conn.Close()
			return nil, err
		}
	}
	u.ctx, u.cancel = context.WithCancelCause(context.Background())
	go func() {
		// 服务端只会发错误过来（比如凭证到期、被撤销）。
		for {
			msg, err := conn.Recv(u.ctx)
			if err != nil {
				u.cancel(err)
				return
			}
			if len(msg) > 0 && msg[0] == msgError {
				u.cancel(remoteError(msg[1:]))
				return
			}
		}
	}()
	return u, nil
}

// Put 发一帧。Seq 为 0 时自动编号。
func (u *Uplink) Put(ctx context.Context, f contract.Frame) error {
	if err := context.Cause(u.ctx); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if f.Seq == 0 {
		f.Seq = u.seq[f.Kind] + 1
	}
	if f.TS == 0 {
		f.TS = time.Now().UnixMilli()
	}
	out := f
	if u.sealed && u.sealer == nil {
		return ErrNoKey
	}
	if u.sealer != nil && !f.IsControl(ctlKey) {
		var err error
		if out, err = u.sealer.Seal(f); err != nil {
			return err
		}
	}
	u.seq[f.Kind] = max(u.seq[f.Kind], f.Seq)
	u.buf = encodeFrame(append(u.buf[:0], msgFrame), out)
	if len(u.buf) > MaxMessage {
		return ErrTooLarge
	}
	if err := u.conn.Send(ctx, u.buf); err != nil {
		if cause := context.Cause(u.ctx); cause != nil {
			return cause
		}
		return err
	}
	return nil
}

// SetKey 换用 k 加密之后的帧（AwaitKey 时第一次给密钥、所有者换了新纪元时跟着换）。旧纪元的密钥不收。
func (u *Uplink) SetKey(k Key) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.sealer == nil {
		s, err := NewSealer(u.addr, k)
		if err != nil {
			return err
		}
		u.sealer, u.sealed = s, true
		return nil
	}
	if k.Epoch <= u.sealer.Epoch() {
		return nil
	}
	return u.sealer.Rekey(k)
}

// HasKey 报告能不能往加密流里发了（不加密的流总是 true）。
func (u *Uplink) HasKey() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.sealed || u.sealer != nil
}

// Err 返回连接被服务端断开的原因；还连着时为 nil。
func (u *Uplink) Err() error { return context.Cause(u.ctx) }

// Close 断开。
func (u *Uplink) Close() error {
	u.cancel(ErrConnClosed)
	return u.conn.Close()
}
