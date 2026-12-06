// Package node 是「远端 Vox 节点」driver：把另一台机器上的一个 profile 当成本机的模型上游。
//
// 两种连法，配置里二选一：
//
//	{"url": "ws://192.168.1.20:8787/v1/node", …}             直接连对方的节点入口（同一局域网、或对方有公网地址）
//	{"rendezvous": "wss://always-on.example/v1/node/signal",   经常开节点牵线，之后点对点（WebRTC）
//	 "signal_token": "vt1.…", …}                               常开节点主人签给本机的牵线凭证
//
// 共同的配置：
//
//	"token":    "vt1.…"     对方节点主人签给本机的调用凭证（RightCall）；也可以用 "token_file"
//	"profile":  "qwen"      对方的 profile 名
//	"identity": "…"         本机身份文件；空 = 内核默认位置（和 vox id 打印的是同一个）
//	"ice_servers": ["stun:…"]  点对点用的 STUN；不配只用本机地址候选（局域网够用，跨 NAT 多半连不上）
//	"spec":     {…}        上次问到的对方能力声明（可选）：启动时对方不在线，也能先按它列出模型、选路
//
// 对方是哪台机器由凭证决定（凭证里的地址就是对方节点的身份），握手时对方要证明自己就是它。
//
// 每次会话在开始前准备（contract.Preparer）：连上对方、握手、对方开会话。准备失败时内核换路线里的
// 下一个候选，调用方感觉不到。点对点链路两台机器之间只建一条，之后每次调用只在上面开一条新通道。
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

func init() { contract.Register("node", Driver{}) }

// Driver 的配置见包注释。
type Driver struct{}

type config struct {
	URL         string         `json:"url,omitempty"`
	Rendezvous  string         `json:"rendezvous,omitempty"`
	SignalToken string         `json:"signal_token,omitempty"`
	Token       string         `json:"token,omitempty"`
	TokenFile   string         `json:"token_file,omitempty"`
	Profile     string         `json:"profile"`
	Identity    string         `json:"identity,omitempty"`
	ICEServers  []string       `json:"ice_servers,omitempty"`
	Spec        *contract.Spec `json:"spec,omitempty"`
	// Latency 是对方上次报的「出第一个字」（List / describe 问来的）。带收字方选路时，没调过之前用它估那台出字的一段。
	Latency *vnode.Latency `json:"latency,omitempty"`
}

// testRTCSettings 给测试注入 WebRTC 网络设置（只用回环地址）。
var testRTCSettings func(*webrtc.SettingEngine)

func rtcConfig(ice []string) streamrtc.Config {
	c := streamrtc.Config{Settings: testRTCSettings}
	for _, u := range ice {
		c.ICEServers = append(c.ICEServers, webrtc.ICEServer{URLs: []string{u}})
	}
	return c
}

// describeTimeout：启动时后台问一次对方的能力声明，问不到不影响启动（对方可能还没开机）。
const describeTimeout = 5 * time.Second

func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("node: config: %w", err)
	}
	if (c.URL == "") == (c.Rendezvous == "") {
		return nil, errors.New("node: config: url 和 rendezvous 必须且只能给一个")
	}
	if c.Rendezvous != "" && c.SignalToken == "" {
		return nil, errors.New("node: config: 经常开节点牵线需要 signal_token")
	}
	if c.Profile == "" {
		return nil, errors.New("node: config: 没写对方的 profile")
	}
	if c.TokenFile != "" {
		if c.Token != "" {
			return nil, errors.New("node: config: token 和 token_file 只能给一个")
		}
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("node: config: %w", err)
		}
		c.Token = strings.TrimSpace(string(b))
	}
	tok, err := stream.ParseToken(c.Token)
	if err != nil {
		return nil, fmt.Errorf("node: config: token: %w", err)
	}
	addr := tok.Addr()
	if !addr.Equal(stream.NodeAddr(addr.Owner)) {
		return nil, errors.New("node: config: token 不是调节点用的凭证")
	}
	path := c.Identity
	if path == "" {
		if path, err = stream.DefaultIdentityPath(); err != nil {
			return nil, err
		}
	}
	id, err := stream.LoadOrCreateIdentity(path)
	if err != nil {
		return nil, fmt.Errorf("node: identity: %w", err)
	}
	m := &model{cfg: c, id: id, target: stream.EncodeID(addr.Owner)}
	m.peer.RTC = rtcConfig(c.ICEServers)
	m.spec = contract.Spec{Modes: []contract.Mode{contract.Unary, contract.ServerStream, contract.Duplex}, Node: m.target}
	m.learn(c.Spec) // 先用上次问到的，后台再问一次最新的
	m.hint = c.Latency
	go m.refresh()
	return m, nil
}

type model struct {
	cfg    config
	id     *stream.Identity
	target string     // 对方节点的机器 ID
	peer   vnode.Peer // 牵线时到对方的点对点链路

	mu   sync.Mutex
	spec contract.Spec  // 对方报的能力声明（Node 换成对方的 ID）；没问到之前是保守的默认值
	hint *vnode.Latency // 对方报的出第一个字（FirstTextHint）
	// 测试用：不经网络直接拿连接。
	dialHook func(ctx context.Context) (stream.Conn, error)
}

// Spec 返回对方 profile 的能力声明。Node 永远是对方的机器 ID：路线的第一跳就是它。
func (m *model) Spec() contract.Spec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spec
}

func (m *model) learn(s *contract.Spec) {
	if s == nil {
		return
	}
	cp := *s
	cp.Node = m.target
	m.mu.Lock()
	m.spec = cp
	m.mu.Unlock()
}

func (m *model) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), describeTimeout)
	defer cancel()
	_ = m.withConn(ctx, func(conn stream.Conn) error {
		w, err := vnode.Describe(ctx, conn, m.dialOpts(), m.cfg.Profile)
		if err == nil {
			m.learn(w.Spec)
			if w.Latency != nil {
				m.mu.Lock()
				m.hint = w.Latency
				m.mu.Unlock()
			}
		}
		return err
	})
}

func (m *model) dialOpts() vnode.DialOptions {
	return vnode.DialOptions{Identity: m.id, Token: m.cfg.Token}
}

// withConn 拿一条到对方的连接交给 fn（握手在 fn 里做）：直连就新开一条 WebSocket；牵线就在点对点链路上开一条新通道
// （链路没有或断了先建，旧链路握手不通时重新牵线再试一次，见 vnode.Peer）。
func (m *model) withConn(ctx context.Context, fn func(stream.Conn) error) error {
	if m.dialHook != nil {
		c, err := m.dialHook(ctx)
		if err != nil {
			return err
		}
		return fn(c)
	}
	if m.cfg.URL != "" {
		c, err := streamws.Dial(ctx, m.cfg.URL)
		if err != nil {
			return err
		}
		return fn(c)
	}
	return m.peer.WithConn(ctx, vnode.ViaRendezvous(m.id, m.cfg.Rendezvous, m.cfg.SignalToken, m.target), fn)
}

// Prepare 连上对方、握手、让对方开好会话。之后的 Run 只搬帧。
func (m *model) Prepare(ctx context.Context, o contract.PrepareOptions) (contract.Prepared, error) {
	var call *vnode.ClientCall
	err := m.withConn(ctx, func(conn stream.Conn) (err error) {
		call, err = vnode.Open(ctx, conn, m.dialOpts(), vnode.Request{
			Op: vnode.OpCall, Profile: m.cfg.Profile, Mode: o.Mode, Params: o.Params, Thread: o.Thread,
			Deliver: o.Deliver,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(o.Deliver) > 0 && !call.Welcome.Delivering {
		// 老版本节点不认委托：照样会调，但字不会推给收字方。宁可这条路不走。
		call.Close()
		return nil, fmt.Errorf("%w：对方节点不支持替本机推字", vnode.ErrBadRequest)
	}
	m.learn(call.Welcome.Spec)
	p := &prepared{model: m, call: call, spec: m.Spec()}
	if o.Renew != nil && call.Welcome.Renews {
		// 开始时没带收字方也续：说话中途加的（UpdateDeliver）同样是短期委托。
		p.ds, p.renew = o.Deliver, o.Renew
		p.kick = make(chan struct{}, 1)
	}
	return p, nil
}

// Run 不经准备直接调用时（内核总会先准备，这里只是让 model 自己也是个完整的 Model）。
func (m *model) Run(ctx context.Context, c contract.Call) error {
	p, err := m.Prepare(ctx, contract.PrepareOptions{Mode: c.Mode, Params: c.Params, Thread: c.Thread})
	if err != nil {
		return err
	}
	defer p.Close()
	return p.Run(ctx, c)
}

type prepared struct {
	model *model
	call  *vnode.ClientCall
	spec  contract.Spec
	// ds 是交给对方的委托，renew 重新生成它们（见 renewLoop）；对方不接受中途换委托（老版本）时 renew 为空，委托到期就送不了了。
	// 说话中途换了收字方（UpdateDeliver）时 ds 跟着换、ver 加一，kick 叫醒 renewLoop 按新的到期时间算。
	mu    sync.Mutex
	ds    []contract.Delegation
	ver   int
	kick  chan struct{}
	renew func() ([]contract.Delegation, error)
}

func (p *prepared) Spec() contract.Spec { return p.spec }

// Route 是对方报的那一段：替人调只用它自己的模型，所以一般是 direct；老版本节点可能又经别的节点转，报那一段的等级。
func (p *prepared) Route() contract.Route { return p.call.Welcome.Route }

func (p *prepared) Close() error { return p.call.Close() }

// UpdateDeliver 说话中途把整组新的收字方交给对方（contract.DeliverUpdater）。对方是不支持中途换的老版本时
// 返回 contract.ErrUnsupported，内核据此报「下次开始说话时生效」。
func (p *prepared) UpdateDeliver(ctx context.Context, ds []contract.Delegation) error {
	if err := p.call.UpdateDeliver(ctx, ds); err != nil {
		return err
	}
	p.mu.Lock()
	p.ds = ds
	p.ver++
	p.mu.Unlock()
	if p.kick != nil {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
	return nil
}

// FirstText 是对方自己量的「收到第一帧输入 → 出第一个字」（contract.Timed），不含两台之间的网络。
func (p *prepared) FirstText() (time.Duration, bool) { return p.call.FirstText() }

// pingRounds：一次 Ping 量几个往返，取中位数。
const pingRounds = 5

// Ping 量本机到对方的往返时间（contract.Pinger）：走和调用一样的路（直连就是新开一条 WebSocket，
// 牵线就是点对点链路上的一条新通道），所以量到的就是调用时帧要走的那段。取中位数。
func (m *model) Ping(ctx context.Context) (time.Duration, error) {
	var r vnode.PingResult
	err := m.withConn(ctx, func(conn stream.Conn) (err error) {
		r, err = vnode.Ping(ctx, conn, m.dialOpts(), pingRounds)
		return err
	})
	if err != nil {
		return 0, err
	}
	return r.Median(), nil
}

// FirstTextHint 是对方报的出第一个字（contract.LatencyHint），给带收字方的选路在没调过之前估那一段。
func (m *model) FirstTextHint() (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hint == nil || m.hint.Samples == 0 {
		return 0, false
	}
	return time.Duration(m.hint.FirstTextMS) * time.Millisecond, true
}

// ProbeDeliver 量本机到对方的往返，同时请对方量它到每个收字方的往返（contract.DeliverProber）：
// 选路算「对方调时最后一段」用。对方量不到的收字方不在 down 里。
func (m *model) ProbeDeliver(ctx context.Context, ds []contract.Delegation) (time.Duration, map[string]time.Duration, error) {
	var (
		r vnode.PingResult
		w vnode.Welcome
	)
	err := m.withConn(ctx, func(conn stream.Conn) (err error) {
		r, w, err = vnode.PingWith(ctx, conn, m.dialOpts(), pingRounds, vnode.Request{Deliver: ds})
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	down := make(map[string]time.Duration, len(w.Down))
	for id, us := range w.Down {
		down[id] = time.Duration(us) * time.Microsecond
	}
	return r.Median(), down, nil
}

func (p *prepared) Run(ctx context.Context, c contract.Call) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { p.call.Close() }) // 本机取消 → 断开 → 对方取消会话
	defer stop()
	if p.renew != nil {
		go p.renewLoop(ctx)
	}
	go func() {
		for {
			select {
			case f, ok := <-c.In:
				if !ok {
					_ = p.call.End(ctx)
					return
				}
				if err := p.call.Send(ctx, f); err != nil {
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		f, err := p.call.Recv(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if f.IsControl(contract.CtlError) {
			continue // 错误由 done 带回来；对方的错误帧不转，免得调用方看到两次
		}
		// 序号和时间戳由本机内核重新编；对方的编号对本机的订阅者没有意义。
		f.Seq, f.TS = 0, 0
		if err := c.Out.Put(ctx, f); err != nil {
			return err
		}
	}
	usage, err := p.call.Result()
	// 对方随 done 报回每个收字方最后送到没有（会话结束后推字还在收尾，那时的情况没法再走输出帧）：
	// 照样作为送字情况交给本机内核，记进会话、发给订阅者。
	for _, d := range p.call.Deliveries() {
		if perr := c.Out.Put(ctx, contract.DeliveryFrame(d)); perr != nil {
			break
		}
	}
	if usage != nil && c.Report != nil {
		c.Report(*usage)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// renewLoop 在会话进行中续委托：交给对方的委托剩下一半有效期时就换发新的，对方换用新委托连收字方，字不断。
// 续不上（连接断了等）、或新委托不比旧的晚到期（收字方签给本机的原凭证快到期了，往下分的委托不会比它长，
// 那要收字方重签凭证，不是续期能解决的）时，按剩下时间的一半再试，旧的过期了就等（中途换了收字方会再叫醒）。
func (p *prepared) renewLoop(ctx context.Context) {
	for {
		p.mu.Lock()
		cur, ver := expiry(p.ds), p.ver
		p.mu.Unlock()
		var wait <-chan time.Time
		if left := time.Until(cur); !cur.IsZero() && left > 0 {
			wait = time.After(max(left/2, minRenewWait))
		}
		select {
		case <-ctx.Done():
			return
		case <-p.kick:
			continue
		case <-wait:
		}
		ds, err := p.renew()
		if err != nil {
			continue
		}
		next := expiry(ds)
		if !next.After(cur) {
			continue // 凭证时间按秒记，刚续过时可能还没往后挪；原凭证快到期时一直挪不动，等旧的过期就停
		}
		if err := p.call.Redeliver(ctx, ds); err != nil {
			continue
		}
		p.mu.Lock()
		if p.ver == ver { // 这期间中途换了收字方：以换后的为准，下一轮按它算
			p.ds = ds
		}
		p.mu.Unlock()
	}
}

// minRenewWait：两次续期尝试之间至少隔多久（快到期时别连着刷）。
const minRenewWait = 200 * time.Millisecond

// expiry 是一批委托里最早到期的时间；有一张看不懂就返回零值（不续）。
func expiry(ds []contract.Delegation) time.Time {
	var out time.Time
	for _, d := range ds {
		tok, err := stream.ParseToken(d.Token)
		if err != nil {
			return time.Time{}
		}
		if na := tok.NotAfter(); out.IsZero() || na.Before(out) {
			out = na
		}
	}
	return out
}
