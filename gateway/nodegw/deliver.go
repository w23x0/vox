package nodegw

// 「A 说的话到 B 看到的字」在节点入口这一侧的两件事（模型见 docs/ROADMAP.md「A 说的话到 B 看到的字（讨论中）」）：
//   - 本机是收字方 B：别的机器（A 自己，或 A 托付的中继）用 op deliver 推字进来，交给 Inbox；
//     A 把声音交给本机调、委托里收字方就是本机时，字不走网，直接进 Inbox。
//   - 本机是 A 托付的中继：调用里带了委托，开会话时把收字方交给内核，内核把字直接推给 B（不绕回 A）。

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
// 否则本机是中继，用委托里的地址直连 B 去推（B 自己验凭证、来源证明和名单）。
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
			out = append(out, &localReceiver{s: s, in: Inbound{From: origin, Via: self}})
			continue
		}
		if d.URL == "" {
			return nil, fmt.Errorf("%w：收字方 %s 没有直连地址（这一期中继只直连收字方）", node.ErrBadRequest, short(d.Node))
		}
		out = append(out, &relayReceiver{id: s.Identity, d: d})
	}
	return out, nil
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
		if d.URL == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rtt, err := (&relayReceiver{id: s.Identity, d: d}).Ping(ctx)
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

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// localReceiver 是「本机就是收字方」：A 把声音交给本机调，字直接进本机的 Inbox。
type localReceiver struct {
	s  *Server
	in Inbound
}

func (r *localReceiver) Node() string { return r.s.Identity.ID() }

func (r *localReceiver) Open(context.Context) (contract.Pusher, error) {
	put, end := r.s.Inbox(r.in)
	return &localPusher{put: put, end: end}, nil
}

func (r *localReceiver) Ping(context.Context) (time.Duration, error) { return 0, nil }

func (r *localReceiver) Delegate(string) (contract.Delegation, error) {
	return contract.Delegation{}, errNoRedelegate
}

var errNoRedelegate = errors.New("nodegw: 替人调时不再把收字方转交给别的机器")

type localPusher struct {
	put  func(contract.Frame) error
	end  func(error)
	once sync.Once
}

func (p *localPusher) Push(_ context.Context, f contract.Frame) error { return p.put(f) }

func (p *localPusher) Close() error {
	p.once.Do(func() { p.end(nil) })
	return nil
}

// relayReceiver 是「本机替 A 推给 B」：凭 A 往下分给本机的凭证和 A 的来源证明，直连 B 的节点入口。
type relayReceiver struct {
	id *stream.Identity
	d  contract.Delegation
}

func (r *relayReceiver) Node() string { return r.d.Node }

func (r *relayReceiver) opts() node.DialOptions {
	return node.DialOptions{Identity: r.id, Token: r.d.Token}
}

func (r *relayReceiver) Open(ctx context.Context) (contract.Pusher, error) {
	conn, err := streamws.Dial(ctx, r.d.URL)
	if err != nil {
		return nil, err
	}
	c, err := node.Deliver(ctx, conn, r.opts(), r.d.Via)
	if err != nil {
		return nil, err
	}
	return node.NewPusher(c), nil
}

func (r *relayReceiver) Ping(ctx context.Context) (time.Duration, error) {
	conn, err := streamws.Dial(ctx, r.d.URL)
	if err != nil {
		return 0, err
	}
	res, _, err := node.PingWith(ctx, conn, r.opts(), downRounds, node.Request{Via: r.d.Via})
	if err != nil {
		return 0, err
	}
	return res.Median(), nil
}

func (r *relayReceiver) Delegate(string) (contract.Delegation, error) {
	return contract.Delegation{}, errNoRedelegate
}
