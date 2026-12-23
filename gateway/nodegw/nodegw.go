// Package nodegw 是本机的节点入口：别的设备连进来，握手（node 包）通过后，这里管放行（Admit）、
// 撤销和凭证到期，再把连接交给上层（exchange）。
//
// 鉴权全在节点协议里（设备身份证明 + 凭证），这一层不看 HTTP 头、不看本机令牌，
// 所以入口要放在 gateway.Guard 的免令牌名单里。
package nodegw

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// Path 是节点入口（Handler）的路径。
const Path = "/v1/node"

// Server 把节点协议连接接到上层，未配置的操作关闭。
type Server struct {
	Identity *stream.Identity
	// Revoked 查撤销名单；nil 不查。
	Revoked func(stream.TokenID) bool
	// Enter 接还没有凭证的设备，由具体服务认人后发凭证。
	Enter func(ctx context.Context, sc *node.ServerConn) error
	// Session 接会话连接，Flow 接一份内容的数据连接。
	Session func(ctx context.Context, sc *node.ServerConn) error
	Flow    func(ctx context.Context, sc *node.ServerConn) error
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
// 握手时的检查只管「能不能开始」；撤销凭证或移出名单之后，已经在跑的长连接也应该停下，所以改了规则要调它。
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

// Check 复查已验过签名和持有者的凭证是否仍准许这次操作。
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
	serve := map[string]func(context.Context, *node.ServerConn) error{
		node.OpEnter: s.Enter, node.OpSession: s.Session, node.OpFlow: s.Flow,
	}[req.Op]
	if serve == nil {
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
	return serve(cctx, sc)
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
