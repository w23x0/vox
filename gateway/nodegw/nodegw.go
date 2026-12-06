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

// 输出订阅的容量，和 wsgw 一样：音频跟不上就丢旧帧，文本 / 控制不丢。
const (
	audioBuf = 50
	otherBuf = 512
)

// Server 把节点协议连接接到一个租户上。
type Server struct {
	Tenant   *engine.Tenant
	Identity *stream.Identity
	// Revoked 查撤销名单；nil 不查。
	Revoked func(stream.TokenID) bool
	// Admit 在握手通过、开会话之前调用，可以做限流、按调用方限并发等；返回错误就拒绝。nil 全放行。
	Admit func(node.Caller, node.Request) error
}

// Serve 处理一条连接（一次调用或一次能力查询），返回时连接已关闭。
func (s *Server) Serve(ctx context.Context, conn stream.Conn) error {
	sc, err := node.Accept(ctx, conn, node.AcceptOptions{Identity: s.Identity, Revoked: s.Revoked})
	if err != nil {
		return err
	}
	req, caller := sc.Request(), sc.Caller()
	if req.Op != node.OpCall && req.Op != node.OpDescribe {
		// 牵线归常开节点（node.Rendezvous），调用入口不接。
		sc.Reject(fmt.Errorf("%w：这里只接调用，不接 %q", node.ErrBadRequest, req.Op))
		return node.ErrBadRequest
	}
	if s.Admit != nil {
		if err := s.Admit(caller, req); err != nil {
			sc.Reject(fmt.Errorf("%w：%v", node.ErrDenied, err))
			return err
		}
	}
	if req.Op == node.OpDescribe {
		return s.describe(ctx, sc, req)
	}

	// 凭证到期就断开：会话 ctx 的期限跟着凭证走（长连接的实时翻译不会因为开始时有效就一直用下去）。
	// 加上和验证时一样的时钟偏差容忍，否则「刚过期、还在容忍范围内」的凭证会握手成功、会话却立刻被掐掉。
	cctx, cancel := context.WithDeadline(ctx, caller.Grant.NotAfter.Add(stream.DefaultSkew))
	defer cancel()
	sess, err := s.Tenant.Open(cctx, engine.OpenOptions{
		Profile: req.Profile, Mode: req.Mode, Params: req.Params, Thread: req.Thread, Caller: caller.ID,
	})
	if err != nil {
		sc.Reject(wireErr(err))
		return err
	}
	audio := sess.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	other := sess.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	info := sess.Info()
	w := node.Welcome{Session: info.ID, Route: contract.Route{Node: info.Node, Security: info.Security}}
	if spec, ok := sess.Spec(); ok {
		w.Spec = &spec
	}
	if err := sc.Welcome(cctx, w); err != nil {
		sess.Cancel()
		sc.Close()
		return err
	}
	sess.Start()

	go func() {
		for {
			f, end, err := sc.Recv(cctx)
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
		if err := sc.Send(cctx, f); err != nil {
			sess.Cancel()
			break
		}
	}
	<-sess.Done()
	var up *contract.Usage
	if u, ok := sess.Usage(); ok {
		up = &u
	}
	sc.Done(sess.Err(), up)
	return nil
}

func (s *Server) describe(ctx context.Context, sc *node.ServerConn, req node.Request) error {
	defer sc.Close()
	for _, p := range s.Tenant.Profiles() {
		if p.Name != req.Profile {
			continue
		}
		r, _ := s.Tenant.ProfileRoute(p.Name)
		return sc.Welcome(ctx, node.Welcome{Spec: p.Spec, Route: r})
	}
	sc.Reject(node.ErrUnknownProfile)
	return node.ErrUnknownProfile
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
