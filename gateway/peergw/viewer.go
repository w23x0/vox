package peergw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
)

// Policy 是看字的人对某个说话人允许什么。零值：只收对方自己调好的字幕（self），不替他调任何模型。
type Policy struct {
	// Token：允许对方把语音交给本机，本机用对方签的短期令牌替他调（对方出钱）。
	Token bool
	// Own：允许用本机的这个 profile 替对方调（本机出钱）。只在对方给不了令牌时用。空 = 不允许。
	Own string
}

// Viewer 是看字的人这一侧：接 talk 连接（挂在 nodegw.Server.Talk 上）。
type Viewer struct {
	// Target 是本机要的语种（target_language）：对方自己调时也按它译。
	Target string
	// Policy 决定对每个说话人允许什么；nil = 都只收字幕。凭证本身由本机签给具体的机器（持有者绑定），
	// 这里再按机器细分「替不替他调」。
	Policy func(node.Caller) Policy
	// OnTalk 在本机这一侧的会话开好、还没 Start 时调（同步调用，订阅要在这里做，才不会漏掉第一帧）。
	OnTalk func(*Talk)
	// Log 记选路结果；nil 不记。
	Log *slog.Logger
}

// Talk 是看字的人这一侧的一次 talk。
type Talk struct {
	Caller   string   // 说话人的机器 ID
	Decision Decision // 这次选的走法和依据
	// Session 是本机给订阅方的会话：两条走法、对方调时中途重连厂商，都是这一个（Profile 为 "peer/<对方 ID>"）。
	// 它本身不调模型：自己调时转发对方发来的字幕，对方调时转发本机替他调的会话的输出。
	Session *engine.Session
}

// Serve 处理一条已通过握手的 talk 连接，返回时连接已关闭。ctx 是这条连接的生命周期
// （nodegw 让它跟着凭证到期和撤销走，断开原因见 context.Cause）。
func (v *Viewer) Serve(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant) error {
	caller := sc.Caller()
	var h Hello
	if err := strict(sc.Request().Params, &h); err != nil {
		sc.Reject(err)
		return err
	}
	var pol Policy
	if v.Policy != nil {
		pol = v.Policy(caller)
	}
	now := time.Now()
	offer := Offer{Target: v.Target}
	if pol.Token && h.Token && h.Driver != "" && contract.CanOpenToken(h.Driver) {
		offer.Token = true
		if h.Upstream != "" {
			offer.TokenLatency = fresh(ten.UpstreamLatency(h.Upstream), now)
		}
	}
	var ownUp string
	if pol.Own != "" {
		if p, ok := ten.Profile(pol.Own); ok {
			offer.Own = true
			if p.Spec != nil {
				ownUp = p.Spec.Upstream
			}
			if ownUp != "" {
				offer.OwnLatency = fresh(ten.UpstreamLatency(ownUp), now)
			}
		} else if v.Log != nil {
			v.Log.Warn("peer talk: 允许替对方调的 profile 不存在", "profile", pol.Own)
		}
	}
	w, _ := json.Marshal(offer)
	// 读写不用 ctx：WebSocket 在读写的 ctx 取消时直接关连接，被撤销时就发不出带原因的 done 了。
	// 改由下面在 ctx 取消时自己收尾。
	io := context.WithoutCancel(ctx)
	if err := sc.Welcome(io, node.Welcome{Talk: w}); err != nil {
		sc.Close()
		return err
	}
	t := &viewerTalk{v: v, ctx: ctx, io: io, ten: ten, tc: sc.Talk(), caller: caller.ID, h: h, pol: pol, offer: offer, ownUp: ownUp}
	defer t.tc.Close()
	d, err := t.negotiate()
	if err != nil {
		t.end(err, nil)
		return err
	}
	if v.Log != nil {
		v.Log.Info("peer talk", "caller", caller.ID, "decision", d.String())
	}
	if d.Route == RouteSelf {
		return t.relay(d)
	}
	return t.callForPeer(d)
}

type viewerTalk struct {
	v      *Viewer
	ctx    context.Context
	io     context.Context
	ten    *engine.Tenant
	tc     *node.TalkConn
	caller string
	h      Hello
	pol    Policy
	offer  Offer
	ownUp  string
}

// end 告诉对方结束（附原因和用量）。ctx 被取消时换成取消的原因（撤销、凭证到期……）。
func (t *viewerTalk) end(err error, usage *contract.Usage) {
	if cause := context.Cause(t.ctx); cause != nil {
		err = cause
	}
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = t.tc.SendDone(sctx, err, usage)
}

// negotiate 答 ping、按要求探测，直到对方发来 start。
func (t *viewerTalk) negotiate() (Decision, error) {
	timer := time.AfterFunc(negotiateTimeout, func() { t.tc.Close() })
	defer timer.Stop()
	stop := context.AfterFunc(t.ctx, func() { t.tc.Close() })
	defer stop()
	for {
		m, err := t.tc.Recv(t.io)
		if err != nil {
			if t.ctx.Err() != nil {
				return Decision{}, context.Cause(t.ctx)
			}
			return Decision{}, err
		}
		if m.Done {
			return Decision{}, fmt.Errorf("peergw: 对方在选走法时结束：%w", errOr(m.Err, node.ErrClosed))
		}
		if m.JSON == nil {
			return Decision{}, fmt.Errorf("%w：选走法之前不该有帧", ErrProtocol)
		}
		var c msg
		if err := strict(m.JSON, &c); err != nil {
			return Decision{}, err
		}
		switch c.T {
		case tPing:
			err = t.tc.SendJSON(t.io, msg{T: tPong, N: c.N})
		case tProbe:
			lat, perr := t.probe(c)
			r := msg{T: tProbed, Latency: lat}
			if perr != nil {
				r.Error = perr.Error()
			}
			err = t.tc.SendJSON(t.io, r)
		case tStart:
			if c.Decision == nil {
				return Decision{}, fmt.Errorf("%w：start 没带 decision", ErrProtocol)
			}
			return *c.Decision, t.check(*c.Decision)
		default:
			return Decision{}, fmt.Errorf("%w：选走法时收到 %q", ErrProtocol, c.T)
		}
		if err != nil {
			return Decision{}, err
		}
	}
}

// check 确认对方选的走法本机允许。
func (t *viewerTalk) check(d Decision) error {
	switch {
	case d.Route == RouteSelf:
		return nil
	case d.Route == RoutePeer && d.Key == KeyToken && t.offer.Token:
		return nil
	case d.Route == RoutePeer && d.Key == KeyOwn && t.offer.Own:
		return nil
	}
	return fmt.Errorf("%w：本机不允许走 %s/%s", node.ErrDenied, d.Route, d.Key)
}

// probe 测本机到服务商：用对方给的令牌，或本机允许替他调的模型。
func (t *viewerTalk) probe(c msg) (time.Duration, error) {
	switch {
	case c.Key == KeyToken && t.offer.Token:
		if c.Token == nil {
			return 0, fmt.Errorf("%w：probe 没带令牌", ErrProtocol)
		}
		m, err := t.openToken(*c.Token)
		if err != nil {
			return 0, err
		}
		up := upstreamOf(m)
		return probe(t.ctx, t.ten, up, func(ctx context.Context) (*engine.Session, error) {
			return t.ten.OpenModel(ctx, engine.AdHocModel{Name: "peer/" + t.caller + "/probe", Driver: c.Token.Driver, Model: m},
				engine.OpenOptions{Mode: contract.Duplex, Params: callParams(t.offer.Target, t.h.Source), Caller: t.caller})
		})
	case c.Key == KeyOwn && t.offer.Own:
		return probe(t.ctx, t.ten, t.ownUp, func(ctx context.Context) (*engine.Session, error) {
			return t.ten.Open(ctx, engine.OpenOptions{Profile: t.pol.Own, Mode: contract.Duplex,
				Params: callParams(t.offer.Target, t.h.Source), Caller: t.caller, Lent: true})
		})
	}
	return 0, fmt.Errorf("%w：本机不允许用 %q 替对方调", node.ErrDenied, c.Key)
}

// openToken 用对方给的令牌打开模型。令牌的 driver 必须是对方 hello 里报的那个。
func (t *viewerTalk) openToken(tok contract.ShortToken) (contract.Model, error) {
	if tok.Driver != t.h.Driver {
		return nil, fmt.Errorf("%w：令牌的 driver %q 和对方报的 %q 不一样", ErrProtocol, tok.Driver, t.h.Driver)
	}
	return contract.OpenToken(tok)
}

func upstreamOf(m contract.Model) string {
	if d, ok := m.(contract.Describer); ok {
		return d.Spec().Upstream
	}
	return ""
}

// relayModel 是本机给订阅方的会话背后的「模型」：不调任何东西，只把 src 里的帧原样交出去。
type relayModel struct {
	spec contract.Spec
	src  <-chan contract.Frame
	err  error // close(src) 之前写好
}

func (r *relayModel) Spec() contract.Spec { return r.spec }

func (r *relayModel) Run(ctx context.Context, c contract.Call) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-r.src:
			if !ok {
				return r.err
			}
			if err := c.Out.Put(ctx, f); err != nil {
				return err
			}
		}
	}
}

// openLocal 开本机给订阅方的会话、交给 OnTalk、启动。
func (t *viewerTalk) openLocal(d Decision, spec contract.Spec, src <-chan contract.Frame) (*relayModel, *engine.Session, error) {
	spec.Modes = []contract.Mode{contract.Duplex}
	spec.Upstream = "" // 它不直连厂商：不能让它进按上游的延迟统计
	spec.AudioIn = nil // 它不收输入（语音由对方经连接送给真正调模型的会话）
	r := &relayModel{spec: spec, src: src}
	s, err := t.ten.OpenModel(t.ctx, engine.AdHocModel{Name: "peer/" + t.caller, Driver: "peer-relay", Model: r},
		engine.OpenOptions{Mode: contract.Duplex, Caller: t.caller})
	if err != nil {
		return nil, nil, err
	}
	if t.v.OnTalk != nil {
		t.v.OnTalk(&Talk{Caller: t.caller, Decision: d, Session: s})
	}
	s.Start()
	return r, s, nil
}

// reader 把对方发来的消息搬进一个 channel；连接断了就关掉它，原因写进 *errp。
func (t *viewerTalk) reader(errp *error) <-chan node.TalkMsg {
	ch := make(chan node.TalkMsg, 64)
	go func() {
		defer close(ch)
		for {
			m, err := t.tc.Recv(t.io)
			if err != nil {
				*errp = fmt.Errorf("%w：%v", node.ErrClosed, err)
				return
			}
			ch <- m
			if m.Done {
				return
			}
		}
	}()
	return ch
}

// relay：对方自己调，本机只把对方发来的字幕交给订阅方。
func (t *viewerTalk) relay(d Decision) error {
	src := make(chan contract.Frame, 256)
	r, local, err := t.openLocal(d, contract.Spec{Node: t.caller}, src)
	if err != nil {
		t.end(err, nil)
		return err
	}
	var connErr error
	ev := t.reader(&connErr)
	var result error
loop:
	for {
		select {
		case m, ok := <-ev:
			switch {
			case !ok:
				result = connErr
				break loop
			case m.Done:
				result = m.Err
				break loop
			case m.End:
			case m.Frame != nil && m.Frame.Kind == contract.KindText:
				select {
				case src <- *m.Frame:
				case <-local.Done():
				}
			default:
				result = fmt.Errorf("%w：对方自己调时只该发字幕", ErrProtocol)
				break loop
			}
		case <-local.Done():
			result = errors.New("peergw: 本机停止了接收")
			break loop
		case <-t.ctx.Done():
			result = context.Cause(t.ctx)
			break loop
		}
	}
	r.err = result
	close(src)
	<-local.Done()
	t.end(result, nil)
	return result
}

// callForPeer：对方把语音交过来，本机替他调（用他的令牌，或本机自己的模型）。
type peerCall struct {
	*viewerTalk
	d      Decision
	src    chan contract.Frame
	cur    *engine.Session
	audio  <-chan contract.Frame
	other  <-chan contract.Frame
	since  time.Time
	usage  *contract.Usage
	ended  bool // 对方的输入结束了
	quick  int  // 连续「连上没多久就断」的次数
	wantTk bool // 正在等对方的令牌
}

func (t *viewerTalk) callForPeer(d Decision) error {
	p := &peerCall{viewerTalk: t, d: d, src: make(chan contract.Frame, 256)}
	// 第一次连厂商同步做：失败就直接告诉对方，不开本机会话。对方收到 ready 之前不会发语音。
	model, err := p.firstModel()
	if err != nil {
		t.end(err, nil)
		return err
	}
	inner, err := p.open(model)
	if err != nil {
		t.end(err, nil)
		return err
	}
	spec, _ := inner.Spec()
	spec.Node = ""
	r, local, err := t.openLocal(d, spec, p.src)
	if err != nil {
		inner.Cancel()
		t.end(err, nil)
		return err
	}
	var connErr error
	ev := t.reader(&connErr)
	result := p.attach(inner)
	var retry <-chan time.Time
	var tokenWait <-chan time.Time
	var curDone <-chan struct{}
	if p.cur != nil {
		curDone = p.cur.Done()
	}
	for result == nil {
		select {
		case m, ok := <-ev:
			switch {
			case !ok:
				result = connErr
			case m.Done:
				result = errOr(m.Err, errPeerDone)
			case m.End:
				p.ended = true
				if p.cur != nil {
					p.cur.CloseInput()
				} else {
					result = errInputDone // 正在重连时说完了：不必再连
				}
			case m.Frame != nil:
				if p.cur != nil {
					_ = p.cur.Send(t.ctx, *m.Frame) // 音频满了丢旧，不阻塞；重连的空当里收到的直接丢
				}
			case m.JSON != nil:
				var c msg
				if err := strict(m.JSON, &c); err != nil {
					result = err
					break
				}
				if c.T != tToken || !p.wantTk {
					result = fmt.Errorf("%w：对方调时收到 %q", ErrProtocol, c.T)
					break
				}
				p.wantTk, tokenWait = false, nil
				model, err := p.tokenModel(c)
				if err == nil {
					var s *engine.Session
					if s, err = p.open(model); err == nil {
						err = p.attach(s)
						curDone = s.Done()
					}
				}
				if err != nil {
					result = err // 重连失败（厂商拒了令牌这类）就结束：重试也没用
				}
			}
		case f, ok := <-p.audio:
			if !ok {
				p.audio = nil
				continue
			}
			p.forward(f, local)
		case f, ok := <-p.other:
			if !ok {
				p.other = nil
				continue
			}
			p.forward(f, local)
		case <-curDone:
			curDone = nil
			s := p.cur
			// 会话结束后订阅还会把剩下的帧交完再关：最后一句字幕不能丢。
			for _, c := range []<-chan contract.Frame{p.audio, p.other} {
				if c == nil {
					continue // 已经读完关了（nil channel 上 range 会永远等）
				}
				for f := range c {
					p.forward(f, local)
				}
			}
			p.cur, p.audio, p.other = nil, nil, nil
			p.usage = sumUsage(p.usage, s)
			err := s.Err()
			if p.ended || err == nil || errors.Is(err, context.Canceled) || t.ctx.Err() != nil {
				result = errOr(err, errInputDone)
				break
			}
			// 厂商那边断了：过一会儿重连（每次重新向对方要令牌），连续很快断就放弃。
			if time.Since(p.since) < quickRun {
				p.quick++
			} else {
				p.quick = 0
			}
			if p.quick >= maxQuickRetries {
				result = err
				break
			}
			if t.v.Log != nil {
				t.v.Log.Info("peer talk: 厂商断开，重连", "caller", t.caller, "err", err)
			}
			retry = time.After(retryBackoff)
		case <-retry:
			retry = nil
			if p.d.Key == KeyToken {
				if err := t.tc.SendJSON(t.io, msg{T: tTokenRequest}); err != nil {
					result = err
					break
				}
				p.wantTk, tokenWait = true, time.After(tokenTimeout)
				continue
			}
			s, err := p.open(nil)
			if err == nil {
				err = p.attach(s)
				curDone = s.Done()
			}
			if err != nil {
				result = err // 重连失败（厂商拒了令牌这类）就结束：重试也没用
			}
		case <-tokenWait:
			result = errors.New("peergw: 等对方的令牌超时")
		case <-local.Done():
			result = errors.New("peergw: 本机停止了接收")
		case <-t.ctx.Done():
			result = context.Cause(t.ctx)
		}
	}
	if p.cur != nil {
		p.cur.Cancel()
		<-p.cur.Done()
		p.usage = sumUsage(p.usage, p.cur)
	}
	if errors.Is(result, errInputDone) {
		result = nil
	}
	r.err = result
	close(p.src)
	<-local.Done()
	if !errors.Is(result, errPeerDone) {
		t.end(result, p.usage)
	}
	return result
}

var (
	errInputDone = errors.New("peergw: 输入结束") // 内部：正常结束
	errPeerDone  = errors.New("peergw: 对方结束了")
)

func errOr(err, def error) error {
	if err != nil {
		return err
	}
	return def
}

// firstModel 拿第一次连厂商用的模型：令牌就同步向对方要一张。own 返回 nil（open 用 profile）。
func (p *peerCall) firstModel() (contract.Model, error) {
	if p.d.Key != KeyToken {
		return nil, nil
	}
	if err := p.tc.SendJSON(p.io, msg{T: tTokenRequest}); err != nil {
		return nil, err
	}
	timer := time.AfterFunc(tokenTimeout, func() { p.tc.Close() })
	defer timer.Stop()
	m, err := p.tc.Recv(p.io)
	if err != nil {
		return nil, fmt.Errorf("peergw: 等对方的令牌：%w", err)
	}
	if m.Done {
		return nil, errOr(m.Err, errPeerDone)
	}
	if m.JSON == nil {
		return nil, fmt.Errorf("%w：等令牌时收到帧", ErrProtocol)
	}
	var c msg
	if err := strict(m.JSON, &c); err != nil {
		return nil, err
	}
	if c.T != tToken {
		return nil, fmt.Errorf("%w：等令牌时收到 %q", ErrProtocol, c.T)
	}
	return p.tokenModel(c)
}

func (p *peerCall) tokenModel(c msg) (contract.Model, error) {
	if c.Error != "" {
		return nil, fmt.Errorf("peergw: 对方签不出令牌：%s", c.Error)
	}
	if c.Token == nil {
		return nil, fmt.Errorf("%w：token 消息没带令牌", ErrProtocol)
	}
	return p.openToken(*c.Token)
}

// open 开一次替对方调的会话（还没 Start）：m 非 nil 用令牌打开的模型，否则用本机允许的 profile。
func (p *peerCall) open(m contract.Model) (*engine.Session, error) {
	o := engine.OpenOptions{Mode: contract.Duplex, Params: callParams(p.offer.Target, p.h.Source), Caller: p.caller}
	if m != nil {
		return p.ten.OpenModel(p.ctx, engine.AdHocModel{Name: "peer/" + p.caller + "/" + KeyToken, Driver: p.h.Driver, Model: m}, o)
	}
	o.Profile, o.Lent = p.pol.Own, true
	return p.ten.Open(p.ctx, o)
}

// attach 订阅、启动替对方调的会话，告诉对方可以说话了（带上模型要的音频格式）。
func (p *peerCall) attach(s *engine.Session) error {
	p.cur, p.since = s, time.Now()
	p.audio = s.Subscribe(queue.Realtime, 50, contract.KindAudio).C()
	p.other = s.Subscribe(queue.Reliable, 512, contract.KindText, contract.KindImage, contract.KindControl).C()
	if p.ended {
		s.CloseInput()
	}
	s.Start()
	var in *contract.AudioFormat
	if spec, ok := s.Spec(); ok {
		in = spec.AudioIn
	}
	return p.tc.SendJSON(p.io, msg{T: tReady, AudioIn: in})
}

// forward 把替对方调的会话的一帧交给本机订阅方；对方要文字就再发一份文字回去。
func (p *peerCall) forward(f contract.Frame, local *engine.Session) {
	if f.IsControl(contract.CtlError) {
		return // 错误由会话结束带出来，这里转了订阅方会看到两次
	}
	if f.Kind == contract.KindAudio {
		select {
		case p.src <- f:
		default: // 订阅方跟不上：音频丢掉
		}
	} else {
		select {
		case p.src <- f:
		case <-local.Done():
		}
	}
	if p.h.Text && f.Kind == contract.KindText {
		_ = p.tc.SendFrame(p.io, f)
	}
}
