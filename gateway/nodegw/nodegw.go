// Package nodegw 是本机的节点入口：别的 Vox 节点带着本机签发的凭证连进来，握手（node 包）通过后，
// 这里管放行名单（Admit）、撤销名单、凭证到期，再把连接交给对应的上层入口。
// 常开节点的牵线入口（SignalHandler）和把本机挂到常开节点上（Register）也在这里。
//
// 鉴权全在节点协议里（凭证 + 机器身份证明），这一层不看 HTTP 头、不看本机令牌，
// 所以入口要放在 gateway.Guard 的免令牌名单里。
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

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// 入口路径。
const (
	Path       = "/v1/node"        // 节点入口（Handler）
	SignalPath = "/v1/node/signal" // 常开节点的牵线入口（SignalHandler）
)

// Server 把节点协议连接接到上层，未配置的操作关闭。
type Server struct {
	Tenant *engine.Tenant
	// TenantFunc 非 nil 时代替 Tenant，每次连接现取：换密钥会重建租户时，节点入口要跟着用新的。
	// 返回错误时这次连接以「没有路线」拒绝（对方会换路）。
	TenantFunc func() (*engine.Tenant, error)
	Identity   *stream.Identity
	// Revoked 查撤销名单；nil 不查。
	Revoked func(stream.TokenID) bool
	// Talk 非 nil 时接 talk（两个互相允许的节点之间「起点说话、终点看字」，见 gateway/peergw）：
	// 握手（凭证要 talk 权限）、撤销名单、Admit、凭证到期由这里管，之后整条连接交给它。
	// ctx 跟着凭证到期和 Recheck 走，断开原因见 context.Cause。
	Talk func(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant) error
	// Caption 接字幕中继，同样受撤销、到期和 Admit 约束，不需要模型租户。
	Caption func(ctx context.Context, sc *node.ServerConn) error
	// Translate 只接获准的原声代译，Plan 只协商。分别启用，互不授予其他操作。
	Translate func(ctx context.Context, sc *node.ServerConn) error
	Plan      func(ctx context.Context, sc *node.ServerConn) error
	// Session 处理会话成员的独立需求，Flow 只接收获准的数据连接。
	Session func(ctx context.Context, sc *node.ServerConn) error
	Flow    func(ctx context.Context, sc *node.ServerConn) error
	// Enter 接还没有凭证的设备，由具体服务认人后发凭证。
	Enter func(ctx context.Context, sc *node.ServerConn) error
	// Admit 在握手通过、交给上层之前调用，可以做限流、按名单放行等；返回错误就拒绝。nil 全放行。
	// Recheck 时对进行中的连接会再调一次。Enter 时对方还没有凭证，Caller.Grant 为 nil。
	Admit func(node.Caller, node.Request) error

	mu    sync.Mutex
	calls map[*activeCall]struct{}
}

// activeCall 是一条进行中的连接，Recheck 据此断开已不再允许的。
type activeCall struct {
	caller node.Caller
	req    node.Request
	cut    context.CancelCauseFunc // 带上断开原因，好让对方知道为什么被断
}

// ActiveCall 是一条进行中的连接，给界面显示「谁正在连着」。
type ActiveCall struct {
	Caller string // 对方机器 ID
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

// Recheck 按当前的撤销名单和 Admit 重新检查每条进行中的连接，不再允许的立即断开，返回断开了几条。
//
// 握手时的检查只管「能不能开始」；节点主人撤销凭证、把机器移出名单之后，已经在跑的长连接（实时翻译一开就是几小时）
// 也应该停下，所以主人改了规则后要调它（cmd/vox 定时调）。
func (s *Server) Recheck() int {
	s.mu.Lock()
	calls := make([]*activeCall, 0, len(s.calls))
	for c := range s.calls {
		calls = append(calls, c)
	}
	s.mu.Unlock()
	n := 0
	for _, c := range calls {
		if err := s.Check(c.caller, c.req); err != nil {
			c.cut(err)
			n++
		}
	}
	return n
}

// Check 复查已验过签名和持有者的凭证是否仍准许这次操作。协商阶段和真正接入时共用。
func (s *Server) Check(c node.Caller, req node.Request) error {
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

// Active 列出进行中的连接。
func (s *Server) Active() []ActiveCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActiveCall, 0, len(s.calls))
	for c := range s.calls {
		out = append(out, ActiveCall{Caller: c.caller.ID})
	}
	return out
}

// Serve 处理一条连接，返回时连接已关闭。
func (s *Server) Serve(ctx context.Context, conn stream.Conn) error {
	sc, err := node.Accept(ctx, conn, node.AcceptOptions{Identity: s.Identity, Revoked: s.Revoked})
	if err != nil {
		return err
	}
	req, caller := sc.Request(), sc.Caller()
	var ten *engine.Tenant
	var serve func(context.Context, *node.ServerConn) error
	switch req.Op {
	case node.OpCaption:
		serve = s.Caption
	case node.OpTranslate:
		serve = s.Translate
	case node.OpPlan:
		serve = s.Plan
	case node.OpSession:
		serve = s.Session
	case node.OpFlow:
		serve = s.Flow
	case node.OpEnter:
		serve = s.Enter
	}
	switch {
	case req.Op == node.OpTalk && s.Talk != nil:
		ten, err = s.tenant()
		if err != nil {
			sc.Reject(fmt.Errorf("%w：%v", node.ErrNoRoute, err))
			return err
		}
	case serve != nil:
		// 各部署独立配置协作权限和代译租户。
	default:
		sc.Reject(fmt.Errorf("%w：这里不接 %q", node.ErrBadRequest, req.Op))
		return node.ErrBadRequest
	}

	// 凭证到期就断开：连接 ctx 的期限跟着凭证走（长连接的实时翻译不会因为开始时有效就一直用下去）。
	// 截止时间和握手告知对方的一致。
	pctx, cut := context.WithCancelCause(ctx)
	defer cut(nil)
	cctx, cancel := context.WithDeadlineCause(pctx, sc.ExpiresAt(), stream.ErrExpired)
	defer cancel()
	live := &activeCall{caller: caller, req: req, cut: cut}
	s.track(live)
	defer s.untrack(live)
	// 先登记再检查：主人在这之后改规则，Recheck 一定能看到这条。
	if err := s.Check(caller, req); err != nil {
		sc.Reject(err)
		return err
	}
	if serve != nil {
		return serve(cctx, sc)
	}
	return s.Talk(cctx, sc, ten)
}

// Handler 返回节点入口的 WebSocket handler（一条 WebSocket = 一次连接）。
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
