package peergw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// SpeakOptions 是起点这一侧的配置。
type SpeakOptions struct {
	// Identity 是本机的机器身份；Token 是终点签给本机的 publish 凭证（vt1.…，地址是对方的节点地址）。
	Identity *stream.Identity
	Token    string
	// Tenant / Profile：本机的模型。起点调时用它；终点调时用它签短期令牌（本机出钱）。
	// Profile 为空 = 本机没有模型，只能由对方用他自己的额度替本机调（要对方允许）。
	Tenant  *engine.Tenant
	Profile string
	// Source 是本机说的语种；空 = 让模型自动识别。
	Source string
	// Text：终点调时，要一份文字发回本机。
	Text bool
	// Force 指定走法（RouteSelf / RoutePeer），调试和真机试用；空 = 按端到端时间选。
	Force   string
	Latency Latency // 可选，传输时间和同路线的端到端出字样本
	// Relay：本机已经在调模型（比如流水线还开着本机要用结果的输出），这次 talk 只把那边的字幕转过去：
	// 固定起点调，不测延迟、不另开会话（同一句话不调两次模型）。Send 只转文字帧，别的帧丢掉；
	// 字幕的语种是本机那个会话的，不按对方要的语种。Profile 可以空。
	Relay bool
}

// Speaker 是起点这一侧的一次 talk。
type Speaker struct {
	// Viewer 是终点的机器 ID（握手时对方已证明自己就是凭证里那个节点）。
	Viewer   string
	Decision Decision
	// AudioIn 是该送的音频格式（接收语音的那个模型要的）；nil = 模型没声明。
	AudioIn *contract.AudioFormat

	o    SpeakOptions
	ctx  context.Context
	io   context.Context // 收发用：不随 ctx 取消（WebSocket 在 ctx 取消时直接关连接）
	tc   *node.TalkConn
	sess *engine.Session // 起点调时本机的会话
	out  chan contract.Frame

	relayDone chan struct{} // Relay：本机说完时关闭
	endOnce   sync.Once

	stopCtx func() bool
	mu      sync.Mutex
	usage   *contract.Usage
	err     error
}

// Speak 在 conn 上连终点、选走法、准备好接收语音的一方，然后返回。ctx 是整次 talk 的生命周期。
//
// 返回之后：Send 送语音（起点调时也可以送别的帧，原样交给本机模型），End 声明说完了；
// Frames 是本机这边能看到的输出（起点调时是本机会话的全部输出，终点调时是终点发回来的文字），
// 必须读到它关闭；之后 Result 给出结束原因和用量。失败时 conn 已关闭。
func Speak(ctx context.Context, conn stream.Conn, o SpeakOptions) (*Speaker, error) {
	if o.Tenant == nil && !o.Relay {
		conn.Close()
		return nil, errors.New("peergw: 没有租户")
	}
	var h Hello
	h.Source, h.Text = o.Source, o.Text
	if o.Relay {
		h.Model, h.Text = true, false
	} else if o.Profile != "" {
		pi, ok := o.Tenant.Profile(o.Profile)
		if !ok {
			conn.Close()
			return nil, fmt.Errorf("%w：%q", engine.ErrUnknownProfile, o.Profile)
		}
		h.Model, h.Driver, h.Token = true, pi.Driver, o.Tenant.CanIssueToken(o.Profile)
		if pi.Spec != nil {
			h.Upstream = pi.Spec.Upstream
		}
	}
	params, _ := json.Marshal(h)
	call, err := node.Open(ctx, conn, node.DialOptions{Identity: o.Identity, Token: o.Token}, node.Request{Op: node.OpTalk, Params: params})
	if err != nil {
		return nil, err
	}
	tok, _ := stream.ParseToken(o.Token) // node.Open 已经解析过
	s := &Speaker{
		Viewer: stream.EncodeID(tok.Addr().Owner), o: o, ctx: ctx, io: context.WithoutCancel(ctx),
		tc: call.Talk(), out: make(chan contract.Frame, 64),
	}
	s.stopCtx = context.AfterFunc(ctx, func() { s.tc.Close() })
	fail := func(err error) (*Speaker, error) {
		s.stopCtx()
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = s.tc.SendDone(sctx, err, nil)
		cancel()
		s.tc.Close()
		return nil, err
	}
	var offer Offer
	if err := strict(call.Welcome.Talk, &offer); err != nil {
		return fail(err)
	}
	d, err := s.choose(h, offer)
	if err != nil {
		return fail(err)
	}
	s.Decision = d
	if err := s.tc.SendJSON(s.io, msg{T: tStart, Decision: &d}); err != nil {
		return fail(err)
	}
	switch {
	case o.Relay:
		s.startRelay()
	case d.Route == RouteSelf:
		err = s.startSelf(offer)
	default:
		err = s.startPeer()
	}
	if err != nil {
		return fail(err)
	}
	return s, nil
}

// choose 看两条走法能不能走，两条都能走时测延迟比较。
func (s *Speaker) choose(h Hello, offer Offer) (Decision, error) {
	if s.o.Relay {
		return Decision{Route: RouteSelf, Reason: "本机已经在调模型，只转发字幕"}, nil
	}
	c := choice{selfOK: h.Model, force: s.o.Force, latency: s.o.Latency}
	if !h.Model {
		c.selfWhy = "起点没有模型"
	}
	var peerLat time.Duration
	switch {
	case h.Token && offer.Token:
		c.peerKey, peerLat = KeyToken, offer.TokenLatency
	case offer.Own:
		c.peerKey, peerLat = KeyOwn, offer.OwnLatency
	case !h.Token && offer.Token:
		c.peerWhy = "起点的模型签不了短期令牌，终点也没允许用他自己的额度"
	case h.Token:
		c.peerWhy = "终点没允许（或用不了）起点的令牌，也没允许用他自己的额度"
	default:
		c.peerWhy = "终点没允许替起点调"
	}
	if !c.selfOK || c.peerKey == "" || c.force != "" || (c.latency.Self.First.Known() && c.latency.Peer.First.Known()) {
		return decide(c) // 已经足以决定，无需额外探测
	}
	now := time.Now()
	ten := s.o.Tenant
	if h.Upstream != "" && !c.latency.Self.First.Known() {
		if c.self = fresh(ten.UpstreamLatency(h.Upstream), now); c.self == 0 {
			lat, err := probe(s.ctx, ten, h.Upstream, func(ctx context.Context) (*engine.Session, error) {
				return ten.Open(ctx, engine.OpenOptions{Profile: s.o.Profile, Mode: contract.Duplex, Params: callParams(offer.Target, s.o.Source)})
			})
			if err != nil {
				c.selfOK, c.selfWhy = false, "起点连不上服务商："+err.Error()
			}
			c.self = lat
		}
	}
	if peerLat == 0 && c.selfOK && (c.self > 0 || c.latency.Self.First.Known()) && !c.latency.Peer.First.Known() {
		lat, err := s.askProbe(c.peerKey)
		if err != nil {
			c.peerKey, c.peerWhy = "", "对方测不到服务商："+err.Error()
		}
		peerLat = lat
	}
	c.peer = peerLat
	rtt, err := s.ping()
	if err != nil {
		return Decision{}, err
	}
	c.rtt = rtt
	return decide(c)
}

// askProbe 请对方测他到服务商的延迟（用令牌时附一张新令牌）。
func (s *Speaker) askProbe(key string) (time.Duration, error) {
	m := msg{T: tProbe, Key: key}
	if key == KeyToken {
		tok, err := s.o.Tenant.IssueToken(s.ctx, s.o.Profile, contract.TokenOptions{})
		if err != nil {
			return 0, fmt.Errorf("签不出令牌：%w", err)
		}
		m.Token = &tok
	}
	if err := s.tc.SendJSON(s.io, m); err != nil {
		return 0, err
	}
	r, err := s.recvJSON(tProbed)
	if err != nil {
		return 0, err
	}
	if r.Error != "" {
		return 0, errors.New(r.Error)
	}
	return r.Latency, nil
}

// ping 在连接上来回 pings 次，取最小的往返。
func (s *Speaker) ping() (time.Duration, error) {
	var best time.Duration
	for i := range pings {
		t0 := time.Now()
		if err := s.tc.SendJSON(s.io, msg{T: tPing, N: i + 1}); err != nil {
			return 0, err
		}
		r, err := s.recvJSON(tPong)
		if err != nil {
			return 0, err
		}
		if r.N != i+1 {
			return 0, fmt.Errorf("%w：pong 序号不对", ErrProtocol)
		}
		if d := max(time.Since(t0), time.Microsecond); best == 0 || d < best {
			best = d
		}
	}
	return best, nil
}

// recvJSON 读下一条控制消息，必须是类型 t（选走法阶段双方一问一答，不会夹着别的）。
func (s *Speaker) recvJSON(t string) (msg, error) {
	timer := time.AfterFunc(negotiateTimeout, func() { s.tc.Close() })
	defer timer.Stop()
	m, err := s.tc.Recv(s.io)
	if err != nil {
		if s.ctx.Err() != nil {
			return msg{}, s.ctx.Err()
		}
		return msg{}, err
	}
	if m.Done {
		return msg{}, fmt.Errorf("peergw: 对方结束了：%w", errOr(m.Err, node.ErrClosed))
	}
	if m.JSON == nil {
		return msg{}, fmt.Errorf("%w：等 %s 时收到帧", ErrProtocol, t)
	}
	var c msg
	if err := strict(m.JSON, &c); err != nil {
		return msg{}, err
	}
	if c.T != t {
		return msg{}, fmt.Errorf("%w：等 %s 时收到 %q", ErrProtocol, t, c.T)
	}
	return c, nil
}

// startSelf：本机开会话，输出给 Frames，字幕再发给对方。
func (s *Speaker) startSelf(offer Offer) error {
	sess, err := s.o.Tenant.Open(s.ctx, engine.OpenOptions{
		Profile: s.o.Profile, Mode: contract.Duplex, Params: callParams(offer.Target, s.o.Source), Caller: "peer/" + s.Viewer,
	})
	if err != nil {
		return err
	}
	s.sess = sess
	if spec, ok := sess.Spec(); ok {
		s.AudioIn = spec.AudioIn
	}
	audio := sess.Subscribe(queue.Realtime, 50, contract.KindAudio).C()
	other := sess.Subscribe(queue.Reliable, 512, contract.KindText, contract.KindImage, contract.KindControl).C()
	sess.Start()
	// 对方那边只会发 done（他停止接收）或断开：都停掉本机会话。
	go func() {
		for {
			m, err := s.tc.Recv(s.io)
			if err != nil {
				select {
				case <-sess.Done(): // 本机会话结束后是我们自己关的连接
				default:
					s.setResult(nil, fmt.Errorf("%w：%v", node.ErrClosed, err))
					sess.Cancel()
				}
				return
			}
			if m.Done {
				s.setResult(nil, errOr(m.Err, errors.New("peergw: 对方停止了接收")))
				sess.Cancel()
				return
			}
		}
	}()
	go func() {
		defer close(s.out)
		for audio != nil || other != nil {
			var f contract.Frame
			var ok bool
			select {
			case f, ok = <-audio:
				if !ok {
					audio = nil
					continue
				}
			case f, ok = <-other:
				if !ok {
					other = nil
					continue
				}
				if f.Kind == contract.KindText {
					_ = s.tc.SendFrame(s.io, f)
				}
			}
			s.out <- f
		}
		<-sess.Done()
		s.setResult(sumUsage(nil, sess), sess.Err())
		u, err := s.Result()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.tc.SendDone(sctx, err, u)
		cancel()
		s.stopCtx()
		s.tc.Close()
	}()
	return nil
}

// startRelay：不开会话，Send 进来的文字帧原样发给对方；对方结束或断开时 Frames 关闭。
func (s *Speaker) startRelay() {
	s.relayDone = make(chan struct{})
	go func() {
		defer close(s.out)
		for {
			m, err := s.tc.Recv(s.io)
			if err != nil {
				select {
				case <-s.relayDone: // 本机说完、自己关的连接
				default:
					s.setResult(nil, fmt.Errorf("%w：%v", node.ErrClosed, err))
				}
				break
			}
			if m.Done {
				s.setResult(nil, errOr(m.Err, errors.New("peergw: 对方停止了接收")))
				break
			}
		}
		s.stopCtx()
		s.tc.Close()
	}()
}

// startPeer：等对方连上厂商（中间按要求签令牌），然后把对方发回来的文字交给 Frames。
func (s *Speaker) startPeer() error {
	for {
		m, err := s.recvAny()
		if err != nil {
			return err
		}
		if m.T == tTokenRequest {
			if err := s.issue(); err != nil {
				return err
			}
			continue
		}
		if m.T != tReady {
			return fmt.Errorf("%w：等对方就绪时收到 %q", ErrProtocol, m.T)
		}
		s.AudioIn = m.AudioIn
		break
	}
	go func() {
		defer close(s.out)
		defer s.stopCtx()
		defer s.tc.Close()
		for {
			m, err := s.tc.Recv(s.io)
			if err != nil {
				s.setResult(nil, fmt.Errorf("%w：%v", node.ErrClosed, err))
				return
			}
			switch {
			case m.Done:
				s.setResult(m.Usage, m.Err)
				return
			case m.Frame != nil:
				s.out <- *m.Frame
			case m.JSON != nil:
				var c msg
				if err := strict(m.JSON, &c); err != nil {
					s.setResult(nil, err)
					return
				}
				switch c.T {
				case tTokenRequest:
					go func() { _ = s.issue() }()
				case tReady: // 对方重连上了厂商
				default:
					s.setResult(nil, fmt.Errorf("%w：收到 %q", ErrProtocol, c.T))
					return
				}
			}
		}
	}()
	return nil
}

// recvAny 读下一条控制消息（终点调、还没就绪时用）。
func (s *Speaker) recvAny() (msg, error) {
	timer := time.AfterFunc(negotiateTimeout, func() { s.tc.Close() })
	defer timer.Stop()
	m, err := s.tc.Recv(s.io)
	if err != nil {
		return msg{}, err
	}
	if m.Done {
		return msg{}, errOr(m.Err, errPeerDone)
	}
	if m.JSON == nil {
		return msg{}, fmt.Errorf("%w：对方就绪前收到帧", ErrProtocol)
	}
	var c msg
	return c, strict(m.JSON, &c)
}

// issue 签一张新令牌交给对方（对方每次连厂商前要一张）。签不出来就把原因告诉对方。
func (s *Speaker) issue() error {
	ctx, cancel := context.WithTimeout(s.io, tokenTimeout)
	defer cancel()
	r := msg{T: tToken}
	tok, err := s.o.Tenant.IssueToken(ctx, s.o.Profile, contract.TokenOptions{})
	if err != nil {
		r.Error = err.Error()
	} else {
		r.Token = &tok
	}
	return s.tc.SendJSON(s.io, r)
}

func (s *Speaker) setResult(u *contract.Usage, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u != nil {
		s.usage = u
	}
	if s.err == nil {
		s.err = err
	}
}

// Send 送一帧（通常是语音；Relay 时是本机会话的字幕帧）。
func (s *Speaker) Send(ctx context.Context, f contract.Frame) error {
	if s.o.Relay {
		if f.Kind != contract.KindText {
			return nil
		}
		return s.tc.SendFrame(ctx, f)
	}
	if s.sess != nil {
		return s.sess.Send(ctx, f)
	}
	return s.tc.SendFrame(ctx, f)
}

// End 声明说完了。
func (s *Speaker) End(ctx context.Context) error {
	if s.o.Relay {
		var err error
		s.endOnce.Do(func() {
			close(s.relayDone)
			err = s.tc.SendDone(ctx, nil, nil)
			s.tc.Close()
		})
		return err
	}
	if s.sess != nil {
		s.sess.CloseInput()
		return nil
	}
	return s.tc.SendEnd(ctx)
}

// Frames 是本机这边能看到的输出，talk 结束时关闭。
func (s *Speaker) Frames() <-chan contract.Frame { return s.out }

// Result 返回结束原因和用量（终点调时是终点报的、替本机调花的用量）。Frames 关闭后才有意义。
func (s *Speaker) Result() (*contract.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage, s.err
}

// Close 立即结束。
func (s *Speaker) Close() {
	if s.sess != nil {
		s.sess.Cancel()
	}
	s.tc.Close()
}
