// Package nodegw 让本机的 profile 能被别的 Vox 节点调用：对方带着本机签发的「调模型」凭证连进来，
// 握手（node 包）通过后，这里在本机开会话、把帧在两边之间搬运。
//
// 鉴权全在节点协议里（凭证 + 机器身份证明），这一层不看 HTTP 头、不看本机令牌，
// 所以入口要放在 gateway.Guard 的免令牌名单里。凭证里的 profile 范围决定对方能调哪些 profile。
package nodegw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// 入口路径。
const (
	Path       = "/v1/node"        // 调用入口（Handler）
	SignalPath = "/v1/node/signal" // 常开节点的牵线入口（SignalHandler）
)

// 输出订阅的容量，和 wsgw 一样：音频跟不上就丢旧帧，文本 / 控制不丢。
const (
	audioBuf = 50
	otherBuf = 512
)

// Server 把节点协议连接接到一个租户上。
type Server struct {
	Tenant *engine.Tenant
	// TenantFunc 非 nil 时代替 Tenant，每次调用现取：桌面 App 换密钥会重建租户，节点入口要跟着用新的。
	// 返回错误时这次调用以「没有路线」拒绝（对方会换路）。
	TenantFunc func() (*engine.Tenant, error)
	Identity   *stream.Identity
	// Revoked 查撤销名单；nil 不查。
	Revoked func(stream.TokenID) bool
	// Admit 在握手通过、开会话之前调用，可以做限流、按调用方限并发、按名单放行等；返回错误就拒绝。nil 全放行。
	// Recheck 时对进行中的调用会再调一次。
	Admit func(node.Caller, node.Request) error
	// Inbox 收别的机器推给本机的字（「A 说的话到 B 看到的字」里本机是 B）。nil 表示本机不收字，推字一律拒绝。
	// 放行照样走 Admit：Caller.Origin 是字是谁的，Request.Op 是 node.OpDeliver。
	Inbox Inbox
	// RTC 是本机替 A 推字、收字方在路由器后面时，经常开节点牵线连它用的 WebRTC 配置（ICE 服务器）。
	RTC streamrtc.Config
	// PeerIdle 是那些点对点链路闲置多久关掉；0 用 PeerIdle 常量。
	PeerIdle time.Duration
	// Limiter 限每台调用方的连接数、替它连收字方的个数和速度（见 limit.go）。nil 不限；cmd/vox 和 App 用 DefaultLimits。
	Limiter *Limiter
	// Skew 是验凭证时允许的时钟偏差，到期断开按同一个值；0 用 stream.DefaultSkew。
	Skew time.Duration

	mu     sync.Mutex
	calls  map[*activeCall]struct{}
	locals map[*localPusher]struct{} // 本机替人调、收字方就是本机的推字，Recheck 一并检查

	peersMu sync.Mutex
	peers   map[string]*node.Peer // 「收字方 ID + 牵线入口」→ 点对点链路
}

// activeCall 是一条进行中的调用（含能力查询），Recheck 据此断开已不再允许的。
type activeCall struct {
	caller node.Caller
	req    node.Request
	cut    context.CancelCauseFunc // 带上断开原因，好让 done 告诉对方为什么被断
}

// ActiveCall 是一条进行中的调用，给界面显示「谁正在用」。
type ActiveCall struct {
	Caller  string // 调用方机器 ID
	Profile string
}

func (s *Server) tenant() (*engine.Tenant, error) {
	if s.TenantFunc != nil {
		return s.TenantFunc()
	}
	if s.Tenant == nil {
		return nil, errors.New("没有租户")
	}
	return s.Tenant, nil
}

func (s *Server) track(c *activeCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[*activeCall]struct{}{}
	}
	s.calls[c] = struct{}{}
}

func (s *Server) untrack(c *activeCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.calls, c)
}

// Recheck 按当前的撤销名单和 Admit 重新检查每条进行中的调用，不再允许的立即断开，返回断开了几条。
//
// 握手时的检查只管「能不能开始」；节点主人撤销凭证、把机器移出名单之后，已经在跑的长会话（实时翻译一开就是几小时）
// 也应该停下，所以主人改了规则后要调它（cmd/vox 每秒调一次，桌面 App 在改名单时调）。
func (s *Server) Recheck() int {
	s.mu.Lock()
	calls := make([]*activeCall, 0, len(s.calls))
	for c := range s.calls {
		calls = append(calls, c)
	}
	s.mu.Unlock()
	n := 0
	for _, c := range calls {
		if err := s.allowed(c.caller, c.req); err != nil {
			c.cut(err)
			n++
		}
	}
	// 本机是收字方、字由本机替 A 调出来（X = B）：不走推字连接，每推一帧会自己查，但没字可推时要靠这里，
	// 名单里关掉 A 的「可以给我送字」、委托到期都立刻断，内核报成「没送到」回给 A。
	s.mu.Lock()
	locals := make([]*localPusher, 0, len(s.locals))
	for p := range s.locals {
		locals = append(locals, p)
	}
	s.mu.Unlock()
	for _, p := range locals {
		if err := p.r.check(); err != nil {
			p.cut(err)
			n++
		}
	}
	return n
}

func (s *Server) allowed(c node.Caller, req node.Request) error {
	if s.Revoked != nil && c.Grant != nil {
		for _, id := range c.Grant.IDs {
			if s.Revoked(id) {
				return stream.ErrRevoked
			}
		}
	}
	if s.Admit != nil {
		if err := s.Admit(c, req); err != nil {
			return fmt.Errorf("%w：%v", node.ErrDenied, err)
		}
	}
	return nil
}

// Active 列出进行中的调用。
func (s *Server) Active() []ActiveCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActiveCall, 0, len(s.calls))
	for c := range s.calls {
		out = append(out, ActiveCall{Caller: c.caller.ID, Profile: c.req.Profile})
	}
	return out
}

// Serve 处理一条连接（一次调用或一次能力查询），返回时连接已关闭。
func (s *Server) Serve(ctx context.Context, conn stream.Conn) error {
	sc, err := node.Accept(ctx, conn, node.AcceptOptions{Identity: s.Identity, Revoked: s.Revoked, Skew: s.Skew})
	if err != nil {
		return err
	}
	req, caller := sc.Request(), sc.Caller()
	if req.Op != node.OpCall && req.Op != node.OpDescribe && req.Op != node.OpList && req.Op != node.OpPing && req.Op != node.OpDeliver {
		// 牵线归常开节点（node.Rendezvous），调用入口不接。
		sc.Reject(fmt.Errorf("%w：这里只接调用，不接 %q", node.ErrBadRequest, req.Op))
		return node.ErrBadRequest
	}
	if req.Op == node.OpDeliver && s.Inbox == nil {
		sc.Reject(fmt.Errorf("%w：本机不收别的机器推来的字", node.ErrDenied))
		return node.ErrDenied
	}
	var ten *engine.Tenant
	if req.Op != node.OpDeliver {
		if ten, err = s.tenant(); err != nil {
			sc.Reject(fmt.Errorf("%w：%v", node.ErrNoRoute, err))
			return err
		}
	}

	// 凭证到期就断开：会话 ctx 的期限跟着凭证走（长连接的实时翻译不会因为开始时有效就一直用下去）。
	// 加上和验证时一样的时钟偏差容忍，否则「刚过期、还在容忍范围内」的凭证会握手成功、会话却立刻被掐掉。
	pctx, cut := context.WithCancelCause(ctx)
	defer cut(nil)
	cctx, cancel := context.WithDeadline(pctx, sc.Expires())
	defer cancel()
	live := &activeCall{caller: caller, req: req, cut: cut}
	s.track(live)
	defer s.untrack(live)
	// 先登记再检查：主人在这之后改规则，Recheck 一定能看到这条。
	if err := s.allowed(caller, req); err != nil {
		sc.Reject(err)
		return err
	}
	// 限频、限连接数：按出示凭证的那台算（中继替 A 推字时算中继，A 让本机替它去连收字方时算 A）。
	release, err := s.Limiter.begin(caller.ID, s.outbound(req))
	if err != nil {
		sc.Reject(err)
		return err
	}
	handedOff := false // 调用开始推字之后，连接数等推字也结束再还
	defer func() {
		if !handedOff {
			release()
		}
	}()
	if req.Op == node.OpPing {
		// 量往返不碰租户里的任何东西，Welcome 之后只回 pong。凭证和 Admit 照样过了上面那关。
		// 带了收字方时先量本机到它们的往返，放在 welcome 里（发起方按整段延迟选由谁调）。
		w := node.Welcome{Down: s.measureDown(cctx, caller, req.Deliver)}
		if err := sc.Welcome(cctx, w); err != nil {
			sc.Close()
			return err
		}
		return sc.ServePing(cctx)
	}
	if req.Op == node.OpDeliver {
		return s.serveDeliver(cctx, ctx, sc, caller)
	}
	if req.Op == node.OpDescribe {
		return s.describe(cctx, sc, ten, req)
	}
	if req.Op == node.OpList {
		return s.list(cctx, sc, ten, caller)
	}
	recv, err := s.receivers(caller, req.Deliver)
	if err != nil {
		sc.Reject(err)
		return err
	}
	sess, err := ten.Open(cctx, engine.OpenOptions{
		Profile: req.Profile, Mode: req.Mode, Params: req.Params, Thread: req.Thread, Caller: caller.ID, Lent: true,
		Deliver: recv,
	})
	if err != nil {
		sc.Reject(wireErr(err))
		return err
	}
	audio := sess.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	other := sess.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	info := sess.Info()
	// 这次调用当前的收字方：说话中途换（deliver，整组替换，验不过的那一个报「没送到」、不断开调用）
	// 和续期（redeliver，按当前这组验）都按它来。开始时没带收字方的调用也认，中途可以加。
	cr := &callRecv{s: s, caller: caller, cur: recv}
	sc.OnDeliver = func(ds []contract.Delegation) { _ = sess.SetDeliver(cr.update(ds)) }
	sc.OnRedeliver(func(ds []contract.Delegation) { s.redeliver(caller, cr.current(), ds) })
	w := node.Welcome{
		Session: info.ID, Route: contract.Route{Node: info.Node, Security: info.Security},
		Delivering: len(recv) > 0, Renews: true, Updates: true,
	}
	if spec, ok := sess.Spec(); ok {
		w.Spec = &spec
	}

	// 收发（包括 Welcome）不直接用会话的 cctx：WebSocket 的读写在 ctx 取消时会直接关连接，那样会话被 Recheck 断开
	// 或凭证到期时，done（带断开原因）就发不出去了。Welcome 也一样：库在写完之后才撤掉对 ctx 的监听，
	// 对方收到 Welcome、立刻被移出名单时，cctx 恰好在这个空当里取消，连接就被库直接关掉（CI 上偶发过）。
	// io 晚 2 秒再跟着停，只为兜住对方不读、写卡住的情况；正常情况下会话结束后 Done 会关连接，读循环随之退出。
	ioctx, stopIO := context.WithCancel(ctx)
	defer stopIO()
	defer context.AfterFunc(cctx, func() { time.AfterFunc(2*time.Second, stopIO) })()
	if err := sc.Welcome(ioctx, w); err != nil {
		sess.Cancel()
		sc.Close()
		return err
	}
	sess.Start()
	handedOff = true
	go func() {
		<-sess.Done()
		<-sess.PushDone() // 会话结束后推字还会收个尾（engine.pushGrace），收完才算不再替它连着收字方
		release()
		cr.release()
	}()

	go func() {
		for {
			f, end, err := sc.Recv(ioctx)
			if err != nil {
				// 对方断开（或我们发完 done 自己关了连接）：会话已结束时 Cancel 什么都不做。
				sess.Cancel()
				return
			}
			if end {
				sess.CloseInput()
				continue
			}
			if err := sess.Send(cctx, f); err != nil {
				sess.Cancel()
				return
			}
		}
	}()

	ac, oc := audio.C(), other.C()
	timed := !sc.WantsTiming()
	for ac != nil || oc != nil {
		var f contract.Frame
		var ok bool
		select {
		case f, ok = <-ac:
			if !ok {
				ac = nil
				continue
			}
		case f, ok = <-oc:
			if !ok {
				oc = nil
				continue
			}
		}
		// 会话出错时内核会发一个错误控制帧；错误改由 done 带过去（带上错误分类），这里不转，
		// 否则对方的内核收到它、自己再报一次，调用方会看到两个错误。
		if f.IsControl(contract.CtlError) {
			continue
		}
		if err := sc.Send(ioctx, f); err != nil {
			sess.Cancel()
			break
		}
		// 第一个字转出去之后报一次本机量到的「收到第一帧输入 → 出第一个字」，调用方据此拆出网络那一段。
		if !timed && f.Kind == contract.KindText {
			if d, ok := sess.FirstText(); ok {
				timed = true
				if err := sc.SendTiming(ioctx, node.Timing{FirstTextUS: max(d.Microseconds(), 1)}); err != nil {
					sess.Cancel()
					break
				}
			}
		}
	}
	<-sess.Done()
	var up *contract.Usage
	if u, ok := sess.Usage(); ok {
		up = &u
	}
	err = sess.Err()
	if cause := context.Cause(pctx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause // 被 Recheck 断开：告诉对方是撤销还是被拒，而不是笼统的「取消」
	}
	// 每个收字方最后送到没有，随 done 报给发起方。推字在会话结束后还要收尾（等收字方确认），等一会儿；
	// 等不到的照当时的情况报（多半还是「在送」，发起方据此知道没等到确认）。
	if len(sess.Deliveries()) > 0 {
		select {
		case <-sess.PushDone():
		case <-time.After(pushDoneWait):
		}
		sc.SetDeliveries(deliveryList(sess.Deliveries()))
	}
	sc.Done(err, up)
	return nil
}

func (s *Server) describe(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant, req node.Request) error {
	defer sc.Close()
	for _, p := range ten.Lendable() {
		if p.Name != req.Profile {
			continue
		}
		return sc.Welcome(ctx, node.Welcome{Spec: p.Spec, Route: lentRoute, Latency: latencyOf(ten, p.Name)})
	}
	sc.Reject(node.ErrUnknownProfile)
	return node.ErrUnknownProfile
}

// lentRoute：替别的机器调只用本机自己的模型，对调用方来说这一段就是直连厂商。
var lentRoute = contract.Route{Security: contract.SecurityDirect}

// list 回这张凭证能调的 profile：凭证限了范围的只列范围内的；只列本机自己能调的（替别人调不再转，见 engine.Tenant.Lendable）。
func (s *Server) list(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant, c node.Caller) error {
	defer sc.Close()
	var out []node.Profile
	for _, p := range ten.Lendable() {
		if c.Grant != nil && !c.Grant.AllowsScope(p.Name) {
			continue
		}
		out = append(out, node.Profile{Name: p.Name, Spec: p.Spec, Route: lentRoute, Latency: latencyOf(ten, p.Name)})
	}
	return sc.Welcome(ctx, node.Welcome{Profiles: out})
}

// latencyOf 是本机自己调这个 profile 出第一个字的表现（没调过为 nil），见 engine.Tenant.ModelLatency。
func latencyOf(t *engine.Tenant, name string) *node.Latency {
	d, n := t.ModelLatency(name)
	if n == 0 {
		return nil
	}
	return &node.Latency{FirstTextMS: max(d.Milliseconds(), 1), Samples: n}
}

// wireErr 把开会话的错误换成节点协议认识的错误值（对方据此判断要不要换路）。
func wireErr(err error) error {
	switch {
	case errors.Is(err, engine.ErrUnknownProfile):
		return fmt.Errorf("%w：%v", node.ErrUnknownProfile, err)
	case errors.Is(err, engine.ErrTooManySessions):
		return fmt.Errorf("%w：%v", node.ErrBusy, err)
	case errors.Is(err, engine.ErrNoRoute):
		return fmt.Errorf("%w：%v", node.ErrNoRoute, err)
	}
	return err
}

// Handler 返回节点入口的 WebSocket handler（一条 WebSocket = 一次调用）。
// 只接非浏览器客户端：带 Origin 头的跨源请求一律拒绝（节点之间不经浏览器）。
func Handler(s *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(stream.MaxMessage + 1)
		_ = s.Serve(r.Context(), streamws.Wrap(c))
	})
}

// SignalHandler 返回常开节点牵线入口的 WebSocket handler。
func SignalHandler(r *node.Rendezvous) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(stream.MaxMessage + 1)
		_ = r.Serve(req.Context(), streamws.Wrap(c))
	})
}

// RegisterOptions 是把本机挂到常开节点上的配置。
type RegisterOptions struct {
	URL   string // 常开节点的牵线入口（ws:// 或 wss://…/v1/node/signal）
	Token string // 常开节点主人签给本机的 RightSignal 凭证
	RTC   streamrtc.Config
	// OnState 报告挂上 / 掉线（可为 nil），给日志用。
	OnState func(registered bool, err error)
}

// Register 把本机挂到常开节点上，别的机器经它牵线后点对点连进来调本机的 profile。
// 掉线后自动重连（退避到最多 30 秒），直到 ctx 取消。凭证被拒（过期、撤销、无权）时不再重试。
func (s *Server) Register(ctx context.Context, o RegisterOptions) error {
	var mu sync.Mutex
	var links []*streamrtc.Link
	defer func() {
		mu.Lock()
		for _, l := range links {
			l.Close()
		}
		mu.Unlock()
	}()
	handle := func(hctx context.Context, from string, offer []byte) ([]byte, error) {
		l, ans, err := streamrtc.AcceptLink(hctx, o.RTC, offer, func(c stream.Conn) { _ = s.Serve(ctx, c) })
		if err != nil {
			return nil, err
		}
		mu.Lock()
		links = slices.DeleteFunc(links, func(l *streamrtc.Link) bool {
			select {
			case <-l.Done():
				return true
			default:
				return false
			}
		})
		links = append(links, l)
		mu.Unlock()
		return ans, nil
	}
	backoff := time.Second
	for {
		conn, err := streamws.Dial(ctx, o.URL)
		if err == nil {
			start := time.Now()
			err = node.Register(ctx, conn, node.DialOptions{Identity: s.Identity, Token: o.Token}, handle, func() {
				if o.OnState != nil {
					o.OnState(true, nil)
				}
			})
			if time.Since(start) > time.Minute {
				backoff = time.Second
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if o.OnState != nil {
			o.OnState(false, err)
		}
		if credentialError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func credentialError(err error) bool {
	for _, e := range []error{stream.ErrBadToken, stream.ErrExpired, stream.ErrRevoked, stream.ErrForbidden, stream.ErrHolder, stream.ErrWrongStream} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
