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
}

// testRTCSettings 给测试注入 WebRTC 网络设置（只用回环地址）。
var testRTCSettings func(*webrtc.SettingEngine)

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
	m.rtc.Settings = testRTCSettings
	for _, u := range c.ICEServers {
		m.rtc.ICEServers = append(m.rtc.ICEServers, webrtc.ICEServer{URLs: []string{u}})
	}
	m.spec = contract.Spec{Modes: []contract.Mode{contract.Unary, contract.ServerStream, contract.Duplex}, Node: m.target}
	m.learn(c.Spec) // 先用上次问到的，后台再问一次最新的
	go m.refresh()
	return m, nil
}

type model struct {
	cfg    config
	id     *stream.Identity
	target string // 对方节点的机器 ID
	rtc    streamrtc.Config

	mu   sync.Mutex
	spec contract.Spec // 对方报的能力声明（Node 换成对方的 ID）；没问到之前是保守的默认值
	link *streamrtc.Link
	// 测试用：不经网络直接拿连接。
	dialHook   func(ctx context.Context) (stream.Conn, error)
	streamHook func(ctx context.Context) (stream.Conn, error) // 对方的流入口
}

// canDeliver：直连的节点才可能代送（听的人要能连到它的流入口）。
func (m *model) canDeliver() bool { return m.cfg.URL != "" || m.streamHook != nil }

// dialStream 连对方的流入口（代送时所有者链路走它）。
func (m *model) dialStream(ctx context.Context) (stream.Conn, error) {
	if m.streamHook != nil {
		return m.streamHook(ctx)
	}
	u, err := vnode.StreamURL(m.cfg.URL)
	if err != nil {
		return nil, err
	}
	return streamws.Dial(ctx, u)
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
		}
		return err
	})
}

func (m *model) dialOpts() vnode.DialOptions {
	return vnode.DialOptions{Identity: m.id, Token: m.cfg.Token}
}

// dial 拿一条到对方的连接：直连就新开一条 WebSocket；牵线就在点对点链路上开一条新通道（链路没有或断了先建）。
// reused 表示用的是之前建好的点对点链路（它可能已经死了而还没被判定断开，见 withConn）。
func (m *model) dial(ctx context.Context) (c stream.Conn, reused bool, err error) {
	if m.dialHook != nil {
		c, err = m.dialHook(ctx)
		return c, false, err
	}
	if m.cfg.URL != "" {
		c, err = streamws.Dial(ctx, m.cfg.URL)
		return c, false, err
	}
	l, reused, err := m.peer(ctx)
	if err != nil {
		return nil, false, err
	}
	if !reused {
		c, err = l.Open(ctx)
		return c, false, err
	}
	// 对方重启过（或网络换了）而链路还没被判定断开时，在旧链路上开通道可能一直等不到打开。
	// 给它几秒，不行就丢掉旧链路重新牵线一次。
	octx, cancel := context.WithTimeout(ctx, linkOpenTimeout)
	c, err = l.Open(octx)
	cancel()
	if err == nil || ctx.Err() != nil {
		return c, err == nil, err
	}
	m.dropLink(l)
	if l, _, err = m.peer(ctx); err != nil {
		return nil, false, err
	}
	c, err = l.Open(ctx)
	return c, false, err
}

// withConn 拿一条连接交给 fn（握手在 fn 里做）。旧链路上通道常常能「打开」（发起方不等对方确认），
// 握手却读不到东西或马上断：对方已经不是建链时那个进程了。这种情况丢掉旧链路、重新牵线再试一次；
// 对方明确回的错误（RemoteError）和本机取消不重试。
func (m *model) withConn(ctx context.Context, fn func(stream.Conn) error) error {
	c, reused, err := m.dial(ctx)
	if err != nil {
		return err
	}
	err = fn(c)
	var re *vnode.RemoteError
	if err == nil || !reused || ctx.Err() != nil || errors.As(err, &re) {
		return err
	}
	m.mu.Lock()
	l := m.link
	m.mu.Unlock()
	if l != nil {
		m.dropLink(l)
	}
	if c, _, err = m.dial(ctx); err != nil {
		return err
	}
	return fn(c)
}

// dropLink 关掉一条判定为死了的链路；已经被别的会话换掉的不动。
func (m *model) dropLink(l *streamrtc.Link) {
	m.mu.Lock()
	if m.link == l {
		m.link = nil
	}
	m.mu.Unlock()
	l.Close()
}

// linkOpenTimeout：在已有链路上开一条通道的上限。活着的链路上只要一个往返。
const linkOpenTimeout = 3 * time.Second

func (m *model) peer(ctx context.Context) (l *streamrtc.Link, reused bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock() // 建链期间别的会话等着用同一条，不各建各的
	if m.link != nil {
		select {
		case <-m.link.Done():
		default:
			return m.link, true, nil
		}
	}
	l, err = streamrtc.DialLink(ctx, m.rtc, func(ctx context.Context, offer []byte) ([]byte, error) {
		conn, err := streamws.Dial(ctx, m.cfg.Rendezvous)
		if err != nil {
			return nil, fmt.Errorf("node: 连常开节点：%w", err)
		}
		return vnode.Connect(ctx, conn, vnode.DialOptions{Identity: m.id, Token: m.cfg.SignalToken}, m.target, offer)
	})
	if err != nil {
		return nil, false, err
	}
	m.link = l
	return l, false, nil
}

// Prepare 连上对方、握手、让对方开好会话。之后的 Run 只搬帧。
//
// 带 Deliver 时请对方把输出直接写进发起方的流：给对方签一张绑定它的写流凭证放进请求，对方接下之后
// 连它的流入口跑所有者链路（验听的人、包密钥、撤销）。链路由 Delivery 留着跨调用用（那台上的流跟着常驻），
// 这次调用结束只是不再占用它。经常开节点牵线（点对点）的机器
// 这期不代送：它们是用户自己的机器，没有对听的人开放的流入口。
func (m *model) Prepare(ctx context.Context, o contract.PrepareOptions) (contract.Prepared, error) {
	var dreq *vnode.Deliver
	if o.Deliver != nil {
		if !m.canDeliver() {
			return nil, fmt.Errorf("%w：经常开节点牵线（点对点）的机器不代送", contract.ErrNoDelivery)
		}
		tok, err := o.Deliver.Token(m.target)
		if err != nil {
			return nil, err
		}
		dreq = &vnode.Deliver{Stream: o.Deliver.Stream, Token: tok, Sealed: o.Deliver.Sealed}
	}
	var call *vnode.ClientCall
	err := m.withConn(ctx, func(conn stream.Conn) (err error) {
		call, err = vnode.Open(ctx, conn, m.dialOpts(), vnode.Request{
			Op: vnode.OpCall, Profile: m.cfg.Profile, Mode: o.Mode, Params: o.Params, Thread: o.Thread, Deliver: dreq,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	m.learn(call.Welcome.Spec)
	p := &prepared{model: m, call: call, spec: m.Spec(), stopOwner: func() {}}
	if dreq != nil {
		if !call.Welcome.Delivering {
			call.Close()
			return nil, fmt.Errorf("%w：对方没接下（不认 deliver 的老版本）", contract.ErrNoDelivery)
		}
		release, err := o.Deliver.Attach(ctx, m.target, func(ctx context.Context) (contract.MsgConn, error) {
			return m.dialStream(ctx)
		})
		if err != nil {
			call.Close()
			return nil, fmt.Errorf("node: 连对方的流入口：%w", err)
		}
		p.stopOwner = release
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
	model     *model
	call      *vnode.ClientCall
	spec      contract.Spec
	stopOwner func() // 代送时：这次调用不再占用所有者链路（链路本身由 Delivery 留着）
}

func (p *prepared) Spec() contract.Spec { return p.spec }

// Route 是对方报的那一段：替人调只用它自己的模型，所以一般是 direct；老版本节点可能又经别的节点转，报那一段的等级。
func (p *prepared) Route() contract.Route { return p.call.Welcome.Route }

func (p *prepared) Close() error {
	p.stopOwner()
	return p.call.Close()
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

// Probe 量往返，顺带拿对方报的：能不能代送、发起方分过凭证的听众到对方的往返、对方调这个 profile 出第一个字的表现
// （contract.Prober）。对方是不认 ping 带 profile 的老版本时去掉 profile 再量一次。
func (m *model) Probe(ctx context.Context) (contract.ProbeReport, error) {
	var r vnode.PingResult
	err := m.withConn(ctx, func(conn stream.Conn) (err error) {
		r, err = vnode.PingProfile(ctx, conn, m.dialOpts(), pingRounds, m.cfg.Profile)
		return err
	})
	if errors.Is(err, vnode.ErrBadRequest) {
		err = m.withConn(ctx, func(conn stream.Conn) (err error) {
			r, err = vnode.Ping(ctx, conn, m.dialOpts(), pingRounds)
			return err
		})
	}
	if err != nil {
		return contract.ProbeReport{}, err
	}
	rep := contract.ProbeReport{RTT: r.Median(), Relay: r.Relay && m.canDeliver(), Listeners: r.Listeners}
	if r.Latency != nil {
		rep.Model = time.Duration(r.Latency.FirstTextMS) * time.Millisecond
		rep.ModelSamples = r.Latency.Samples
	}
	return rep, nil
}

// DelegateProbe 从调对方的凭证往下分一张「只能量、绑定 holder」的给听的人（contract.ProbeDelegator）。
// 分凭证靠凭证里自带的末层私钥，不用本机身份；有效期不晚于手里的凭证。只有直连的对方能代送（听的人
// 要能连到它的流入口），经常开节点牵线的回 ErrNoDelivery。
func (m *model) DelegateProbe(holder string, notAfter time.Time) (string, string, error) {
	if !m.canDeliver() || m.cfg.URL == "" {
		return "", "", fmt.Errorf("%w: %s is reached through a rendezvous node, listeners can't connect to it", contract.ErrNoDelivery, m.target)
	}
	pub, err := stream.ParseID(holder)
	if err != nil {
		return "", "", err
	}
	tok, err := stream.ParseToken(m.cfg.Token)
	if err != nil {
		return "", "", err
	}
	if tn := tok.NotAfter(); tn.Before(notAfter) {
		notAfter = tn
	}
	pt, err := tok.Attenuate(stream.Caveats{Rights: stream.RightProbe, Holder: pub, NotAfter: notAfter})
	if err != nil {
		return "", "", err
	}
	return m.cfg.URL, pt.String(), nil
}

func (p *prepared) Run(ctx context.Context, c contract.Call) error {
	defer p.stopOwner() // 对方先写完字再发 done（见 nodegw），所以调用结束时可以不再占用所有者链路
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { p.call.Close() }) // 本机取消 → 断开 → 对方取消会话
	defer stop()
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
	if usage != nil && c.Report != nil {
		c.Report(*usage)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
