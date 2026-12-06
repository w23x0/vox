package nodegw

// 「A 说的话到 B 看到的字」在节点入口这一侧的两件事（模型见 docs/ROADMAP.md「A 说的话到 B 看到的字（讨论中）」）：
//   - 本机是收字方 B：别的机器（A 自己，或 A 托付的中继）用 op deliver 推字进来，交给 Inbox；
//     A 把声音交给本机调、委托里收字方就是本机时，字不走网，直接进 Inbox。
//   - 本机是 A 托付的中继：调用里带了委托，开会话时把收字方交给内核，内核把字直接推给 B（不绕回 A）。
//     B 有直连地址就直连；B 在路由器后面时经委托里的常开节点牵线、点对点连 B（凭 A 往下分的、只能连 B 的牵线凭证）。
//     委托是短期的；会话还在时 A 在过期前发来新的（redeliver），这里先用新委托连好 B，在推字间隙收掉旧连接、换上新的。
//     替人去连收字方受 Limiter 限制（连接数、速度），见 limit.go。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// Inbound 是别的机器推给本机的一路字。
type Inbound struct {
	// From 是字是谁的（说话那台的机器 ID，凭证根层绑定的那台）。
	From string
	// Via 是替它推过来的机器：A 托付的中继；A 把声音交给本机调时是本机自己。A 自己推时为空。
	Via string
}

// Inbox 收别的机器推给本机的字。每一路开始时调 Open 一次，返回的 put 收这一路的帧（文本、控制帧），
// end 在这一路结束时调用（err 为 nil 是对方正常送完）。put 返回错误会断开这一路，对方会收到这个错误。
type Inbox func(in Inbound) (put func(contract.Frame) error, end func(error))

// serveDeliver 处理 op deliver（Admit 已在 Serve 里按来源机器过了）。
func (s *Server) serveDeliver(cctx, ctx context.Context, sc *node.ServerConn, c node.Caller) error {
	in := Inbound{From: c.Origin}
	if c.Origin != c.ID {
		in.Via = c.ID
	}
	// 收发不用 cctx（理由同调用：被 Recheck 断开或凭证到期时 done 要能带着原因发出去）；cctx 结束时主动回 done。
	ioctx, stopIO := context.WithCancel(ctx)
	defer stopIO()
	if err := sc.Welcome(ioctx, node.Welcome{}); err != nil {
		sc.Close()
		return err
	}
	put, end := s.Inbox(in)
	stop := context.AfterFunc(cctx, func() {
		err := context.Cause(cctx)
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		if err == nil {
			err = cctx.Err()
		}
		sc.Done(err, nil)
	})
	defer stop()
	err := sc.ServeDeliver(ioctx, put)
	if cerr := context.Cause(cctx); cerr != nil && !errors.Is(cerr, context.Canceled) {
		err = cerr
	}
	end(err)
	return err
}

// receivers 把调用里带来的委托变成内核的收字方。委托给的就是本机时（本机是 B），验过委托和名单后直接进 Inbox；
// 否则本机是中继，按委托里给的办法连 B 去推：直连地址，或经常开节点牵线点对点（B 自己验凭证、来源证明和名单）。
func (s *Server) receivers(c node.Caller, ds []contract.Delegation) ([]contract.Receiver, error) {
	if len(ds) == 0 {
		return nil, nil
	}
	self := s.Identity.ID()
	var out []contract.Receiver
	seen := map[string]bool{}
	for _, d := range ds {
		if seen[d.Node] {
			return nil, fmt.Errorf("%w：收字方 %s 重复", node.ErrBadRequest, short(d.Node))
		}
		seen[d.Node] = true
		if d.Node == self {
			if s.Inbox == nil {
				return nil, fmt.Errorf("%w：本机不收别的机器推来的字", node.ErrDenied)
			}
			origin, g, err := node.CheckDelegation(s.Identity, d, c.Pub, s.Revoked, time.Now())
			if err != nil {
				return nil, err
			}
			if err := s.allowed(node.Caller{ID: c.ID, Pub: c.Pub, Grant: g, Origin: origin}, node.Request{Op: node.OpDeliver}); err != nil {
				return nil, err
			}
			out = append(out, &localReceiver{
				s: s, in: Inbound{From: origin, Via: self},
				caller: node.Caller{ID: c.ID, Pub: c.Pub, Grant: g, Origin: origin}, notAfter: g.NotAfter,
			})
			continue
		}
		if !reachable(d) {
			return nil, fmt.Errorf("%w：收字方 %s 既没有直连地址、也没有牵线入口和牵线凭证", node.ErrBadRequest, short(d.Node))
		}
		out = append(out, &relayReceiver{s: s, d: d})
	}
	return out, nil
}

// outbound 是这次请求要本机替调用方去连几个收字方（推字或量往返）；本机自己就是收字方的不算。
func (s *Server) outbound(req node.Request) int {
	if req.Op != node.OpCall && req.Op != node.OpPing {
		return 0
	}
	n := 0
	for _, d := range req.Deliver {
		if d.Node != s.Identity.ID() {
			n++
		}
	}
	return n
}

// redeliver 处理调用进行中 A 发来的新委托（续期）：必须是开会话时那一批收字方，一个都不能多、不能少
// （中途改「送到」是另一回事，不在续期里）。验不过的整批忽略：旧委托照用到过期，会话本身不断。
func (s *Server) redeliver(c node.Caller, recv []contract.Receiver, ds []contract.Delegation) {
	if len(ds) != len(recv) {
		return
	}
	byNode := make(map[string]contract.Delegation, len(ds))
	for _, d := range ds {
		byNode[d.Node] = d
	}
	type apply func()
	var todo []apply
	for _, r := range recv {
		d, ok := byNode[r.Node()]
		if !ok {
			return
		}
		switch r := r.(type) {
		case *localReceiver:
			// 本机就是收字方：和开会话时一样验（凭证、来源就是调用方本人、名单），过了就把到期时间往后挪。
			_, g, err := node.CheckDelegation(s.Identity, d, c.Pub, s.Revoked, time.Now())
			if err != nil {
				return
			}
			todo = append(todo, func() { r.extend(g.NotAfter) })
		case *relayReceiver:
			// 本机是中继：收字方自己验新凭证和来源证明，这里只看它是不是绑给本机、送给同一台的。
			tok, err := stream.ParseToken(d.Token)
			if err != nil || stream.EncodeID(tok.Addr().Owner) != d.Node || !reachable(d) {
				return
			}
			todo = append(todo, func() { r.renew(d) })
		default:
			return
		}
	}
	for _, f := range todo {
		f()
	}
}

// measureDown 量本机到每个收字方的往返（发起方据此算「本机调时最后一段」）。量不到的不报。
func (s *Server) measureDown(ctx context.Context, c node.Caller, ds []contract.Delegation) map[string]int64 {
	if len(ds) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, downTimeout)
	defer cancel()
	self := s.Identity.ID()
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]int64{}
	)
	for _, d := range ds {
		if d.Node == self {
			out[d.Node] = 0 // 本机就是收字方：没有最后一段
			continue
		}
		if !reachable(d) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rtt, err := (&relayReceiver{s: s, d: d}).Ping(ctx)
			if err != nil {
				return
			}
			mu.Lock()
			out[d.Node] = max(rtt.Microseconds(), 1)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// downTimeout：量到收字方的上限（ping 带收字方时 welcome 要等它量完）。
const downTimeout = 3 * time.Second

// downRounds：量到收字方时的往返次数，取中位数。
const downRounds = 3

// PeerIdle：替人推字建的点对点链路闲置多久关掉。一次会话里推字一直在用，会话之间留一会儿，下一句话省掉牵线。
const PeerIdle = 5 * time.Minute

// peer 返回到委托里那台收字方的点对点链路（按「收字方 + 牵线入口」各一条：别人在委托里填个假的牵线入口，
// 建出来的链路也只给填了同一个入口的委托用，不会顶掉经真牵线入口建的那条）。断了、闲置关掉的顺手清理。
func (s *Server) peer(d contract.Delegation) *node.Peer {
	key := d.Node + " " + d.Rendezvous
	s.peersMu.Lock()
	defer s.peersMu.Unlock()
	if p := s.peers[key]; p != nil {
		return p
	}
	for k, p := range s.peers {
		if p.Done() {
			delete(s.peers, k)
		}
	}
	if s.peers == nil {
		s.peers = map[string]*node.Peer{}
	}
	idle := s.PeerIdle
	if idle == 0 {
		idle = PeerIdle
	}
	p := &node.Peer{RTC: s.RTC, Idle: idle}
	s.peers[key] = p
	return p
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// localReceiver 是「本机就是收字方」：A 把声音交给本机调，字直接进本机的 Inbox。
//
// 字不走网，没有推字连接替它卡凭证到期和名单，所以每推一帧自己查：委托（加上时钟偏差）过期了、
// 或主人把 A 移出名单 / 关掉「可以给我送字」，就不再收（和别的机器推进来时被 Recheck 断开一样）。
// 续期（redeliver）把到期时间往后挪。
type localReceiver struct {
	s      *Server
	in     Inbound
	caller node.Caller // 按送字检查放行用：Origin 是 A

	mu       sync.Mutex
	notAfter time.Time
}

func (r *localReceiver) Node() string { return r.s.Identity.ID() }

func (r *localReceiver) Open(context.Context) (contract.Pusher, error) {
	put, end := r.s.Inbox(r.in)
	return &localPusher{r: r, put: put, end: end}, nil
}

func (r *localReceiver) extend(na time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if na.After(r.notAfter) {
		r.notAfter = na
	}
}

// check 报告这一刻还能不能收 A 的字。
func (r *localReceiver) check() error {
	r.mu.Lock()
	na := r.notAfter
	r.mu.Unlock()
	skew := r.s.Skew
	if skew == 0 {
		skew = stream.DefaultSkew
	}
	if time.Now().After(na.Add(skew)) {
		return fmt.Errorf("%w：送字委托已到期", stream.ErrExpired)
	}
	return r.s.allowed(r.caller, node.Request{Op: node.OpDeliver})
}

func (r *localReceiver) Ping(context.Context) (time.Duration, error) { return 0, nil }

func (r *localReceiver) Delegate(string) (contract.Delegation, error) {
	return contract.Delegation{}, errNoRedelegate
}

var errNoRedelegate = errors.New("nodegw: 替人调时不再把收字方转交给别的机器")

type localPusher struct {
	r    *localReceiver
	put  func(contract.Frame) error
	end  func(error)
	once sync.Once
	err  error // 被停下的原因（到期、移出名单）
}

func (p *localPusher) Push(_ context.Context, f contract.Frame) error {
	if p.err != nil {
		return p.err
	}
	if err := p.r.check(); err != nil {
		p.err = err
		p.once.Do(func() { p.end(err) })
		return err
	}
	return p.put(f)
}

func (p *localPusher) Close() error {
	p.once.Do(func() { p.end(nil) })
	return p.err
}

// reachable：委托里有没有连得到 B 的办法。
func reachable(d contract.Delegation) bool {
	return d.URL != "" || d.Rendezvous != "" && d.SignalToken != ""
}

// relayReceiver 是「本机替 A 推给 B」：凭 A 往下分给本机的凭证和 A 的来源证明，连 B 的节点入口
// （直连，或经常开节点牵线后在点对点链路上开一条通道）。
// A 续期时 renew 换上新委托：之后新开的连接用它，正在推的那条由 relayPusher 换成新连接。
type relayReceiver struct {
	s *Server

	mu sync.Mutex
	d  contract.Delegation
	p  *relayPusher // 正在推的那条（会话只开一条）
}

func (r *relayReceiver) Node() string { return r.cur().Node }

func (r *relayReceiver) cur() contract.Delegation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.d
}

func (r *relayReceiver) opts(d contract.Delegation) node.DialOptions {
	return node.DialOptions{Identity: r.s.Identity, Token: d.Token}
}

// withConn 拿一条到 B 的连接交给 fn：有直连地址就直连（优先：少一次牵线），否则经牵线的点对点链路。
func (r *relayReceiver) withConn(ctx context.Context, d contract.Delegation, fn func(stream.Conn) error) error {
	if d.URL != "" {
		conn, err := streamws.Dial(ctx, d.URL)
		if err != nil {
			return err
		}
		return fn(conn)
	}
	return r.s.peer(d).WithConn(ctx, node.ViaRendezvous(r.s.Identity, d.Rendezvous, d.SignalToken, d.Node), fn)
}

func (r *relayReceiver) dial(ctx context.Context, d contract.Delegation) (c *node.ClientCall, err error) {
	err = r.withConn(ctx, d, func(conn stream.Conn) (err error) {
		c, err = node.Deliver(ctx, conn, r.opts(d), d.Via)
		return err
	})
	return c, err
}

func (r *relayReceiver) Open(ctx context.Context) (contract.Pusher, error) {
	d := r.cur()
	c, err := r.dial(ctx, d)
	if err != nil {
		return nil, err
	}
	p := &relayPusher{r: r, c: c, tok: d.Token}
	r.mu.Lock()
	r.p = p
	latest := r.d
	r.mu.Unlock()
	if latest.Token != d.Token { // 连的时候刚好续了一次
		go p.switchTo(latest)
	}
	return p, nil
}

func (r *relayReceiver) renew(d contract.Delegation) {
	r.mu.Lock()
	r.d = d
	p := r.p
	r.mu.Unlock()
	if p != nil {
		go p.switchTo(d)
	}
}

func (r *relayReceiver) Ping(ctx context.Context) (time.Duration, error) {
	d := r.cur()
	var res node.PingResult
	err := r.withConn(ctx, d, func(conn stream.Conn) (err error) {
		res, _, err = node.PingWith(ctx, conn, r.opts(d), downRounds, node.Request{Via: d.Via})
		return err
	})
	if err != nil {
		return 0, err
	}
	return res.Median(), nil
}

func (r *relayReceiver) Delegate(string) (contract.Delegation, error) {
	return contract.Delegation{}, errNoRedelegate
}

// relayPusher 是替 A 推给 B 的那条连接，续期时换成用新委托连的新连接。
type relayPusher struct {
	r *relayReceiver

	mu     sync.Mutex // Push、Close 和换连接互斥
	c      *node.ClientCall
	tok    string // c 用的委托
	closed bool
}

func (p *relayPusher) Push(ctx context.Context, f contract.Frame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.c.Send(ctx, f)
}

func (p *relayPusher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return closeDeliver(p.c)
}

// switchTo 换用委托 d：先连好 B（不占锁，推字照常走旧连接），再在推字间隙收掉旧连接、从新连接接着推。
// 旧连接收尾要等 B 确认收完，所以 B 不会先看到新连接上的字、再看到旧连接上落后的字。
// 连不上就隔一会儿再试，直到推字结束或又来了更新的委托；B 明确拒绝（比如 A 已被移出名单）时不再试，
// 旧连接照用到 B 按旧委托到期断开。
func (p *relayPusher) switchTo(d contract.Delegation) {
	backoff := time.Second
	for {
		if !p.wants(d) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), switchTimeout)
		nc, err := p.r.dial(ctx, d)
		cancel()
		if err == nil {
			p.mu.Lock()
			if p.closed || p.r.cur().Token != d.Token {
				p.mu.Unlock()
				nc.Close()
				return
			}
			old := p.c
			p.c, p.tok = nc, d.Token
			_ = closeDeliver(old)
			p.mu.Unlock()
			return
		}
		var re *node.RemoteError
		if errors.As(err, &re) {
			return
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

// wants 报告还要不要换成 d：推字没结束、d 还是最新的那张、还没换上。
func (p *relayPusher) wants(d contract.Delegation) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && p.tok != d.Token && p.r.cur().Token == d.Token
}

// switchTimeout：续期时连新连接的上限。
const switchTimeout = 10 * time.Second

func closeDeliver(c *node.ClientCall) error {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return node.DeliverClose(ctx, c)
}

// closeTimeout：送完之后等收字方确认的上限（同 node 包里推字连接的）。
const closeTimeout = 5 * time.Second
