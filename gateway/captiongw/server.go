package captiongw

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
)

// Server 只存在线的接收端，不保存字幕。每个服务实例用自己的 Server，零值可用。
type Server struct {
	mu      sync.Mutex
	waiting map[Route]*receiver
	plans   map[Route]*permission // 非 nil 时只接受已协商通过的发送端
}

type receiver struct {
	authorized context.Context // 只随接收者本身的连接、到期和撤权结束
	ctx        context.Context
	stop       context.CancelCauseFunc
	conn       *node.TalkConn
	ready      chan struct{} // 接收端的 welcome 已写完
	claimed    bool          // 同一时刻只有一个发送端
}

func (s *Server) join(ctx context.Context, sc *node.ServerConn, r Route, send bool) (*receiver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dst := s.waiting[r]
	if send {
		if dst == nil || dst.ctx.Err() != nil {
			return nil, node.ErrOffline
		}
		if s.plans != nil {
			permit := s.plans[r]
			if permit == nil || permit.ctx.Err() != nil || permit.dst != dst || permit.id != sc.Caller().Grant.IDs[0] {
				return nil, node.ErrDenied
			}
		}
		if !dst.claimed {
			dst.claimed = true
			return dst, nil
		}
	} else if dst == nil || dst.ctx.Err() != nil {
		if s.waiting == nil {
			s.waiting = make(map[Route]*receiver)
		}
		cctx, stop := context.WithCancelCause(ctx)
		dst = &receiver{authorized: ctx, ctx: cctx, stop: stop, conn: sc.Talk(), ready: make(chan struct{})}
		s.waiting[r] = dst
		return dst, nil
	}
	return nil, fmt.Errorf("%w：这一路字幕已经连接", node.ErrDenied)
}

// Serve 接在 nodegw.Server 的 Caption 上。每条连接都经过握手、撤销和到期检查。
func (s *Server) Serve(ctx context.Context, sc *node.ServerConn) error {
	return s.serve(ctx, sc, true)
}

// Receive 只接受字幕接收端，给只开放代译、未开放字幕中继的部署使用。
func (s *Server) Receive(ctx context.Context, sc *node.ServerConn) error {
	return s.serve(ctx, sc, false)
}

func (s *Server) serve(ctx context.Context, sc *node.ServerConn, allowRelay bool) error {
	c := sc.Caller()
	r, err := routeFor(c.Grant, c.ID)
	if err != nil {
		sc.Reject(err)
		return err
	}
	send := c.ID == r.From
	if send && !allowRelay {
		sc.Reject(node.ErrDenied)
		return node.ErrDenied
	}
	dst, err := s.join(ctx, sc, r, send)
	if err != nil {
		sc.Reject(err)
		return err
	}
	defer sc.Close()
	defer dst.stop(node.ErrOffline)
	if !send {
		defer func() {
			s.mu.Lock()
			if s.waiting[r] == dst {
				delete(s.waiting, r)
			}
			s.mu.Unlock()
		}()
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(wctx, node.Welcome{})
	cancel()
	if err != nil {
		return err
	}

	tc := dst.conn
	if send {
		tc = sc.Talk()
		err = forward(ctx, tc, dst)
		if err == nil {
			dst.stop(io.EOF)
		} else {
			dst.stop(node.ErrOffline)
		}
	} else {
		close(dst.ready)
		err = watch(dst)
	}
	// 先告知本端原因再关闭连接。不给另一端透露凭证、具体撤销原因或请求内容。
	end, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if e := tc.SendDone(end, err, nil); err == nil {
		err = e
	}
	return err
}

// 只读连接也必须读断线和非法上行消息。Recv 在 Serve 关闭连接时解除阻塞。
func watch(dst *receiver) error {
	go func() {
		_, err := dst.conn.Recv(context.Background())
		if err != nil {
			dst.stop(node.ErrOffline)
		} else {
			dst.stop(node.ErrBadRequest)
		}
	}()
	<-dst.ctx.Done()
	if err := context.Cause(dst.ctx); err != io.EOF {
		return err
	}
	return nil
}

// 每帧开始前检查两端。写到一半取消 WebSocket 的 Write 会关闭整个接收连接，
// 导致对端拿不到结束原因。已开始的这一帧由接收者的权限和写超时约束，
// 发送端退出后不再开始下一帧。接收者自己被撤权时仍立即中断写入。
func (dst *receiver) send(ctx context.Context, f contract.Frame) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if dst.ctx.Err() != nil {
		return node.ErrOffline
	}
	write, cancel := context.WithTimeout(dst.authorized, 5*time.Second)
	defer cancel()
	if err := dst.conn.SendFrame(write, f); err != nil {
		return node.ErrOffline
	}
	return nil
}

// forward 顺序直写当前接收连接，不设离线队列。任一侧退出后必须重新配对。
func forward(ctx context.Context, src *node.TalkConn, dst *receiver) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	unlink := context.AfterFunc(dst.ctx, func() { stop(node.ErrOffline) })
	defer unlink()
	select {
	case <-dst.ready:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	// 读与取消分开。直接取消 WebSocket 的 Read 会关闭整条连接，无法再回传撤权原因。
	messages := make(chan node.TalkMsg)
	go func() {
		for {
			m, err := src.Recv(context.Background())
			if err != nil {
				stop(node.ErrClosed)
				return
			}
			select {
			case <-ctx.Done():
				return
			case messages <- m:
			}
			if m.Frame == nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case m := <-messages:
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if dst.ctx.Err() != nil {
				return node.ErrOffline
			}
			if m.End {
				return nil
			}
			c, err := decodeFrame(m.Frame)
			if err != nil {
				return fmt.Errorf("%w：%v", node.ErrBadRequest, err)
			}
			// 只转发已识别的快照字段，保留原有帧序号和媒体时间。
			m.Frame.Data, err = json.Marshal(c)
			if err != nil {
				return err
			}
			if err := dst.send(ctx, *m.Frame); err != nil {
				return err
			}
		}
	}
}
