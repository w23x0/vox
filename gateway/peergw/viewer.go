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
)

// Viewer 是终点这一侧：接 talk 连接（挂在 nodegw.Server.Talk 上）。只收字幕，不替对方调模型。
type Viewer struct {
	// Target 是本机要的语种（target_language），对方调模型时按它译。
	Target string
	// OnTalk 在本机这一侧的会话开好、还没 Start 时调（同步调用，订阅要在这里做，才不会漏掉第一帧）。
	OnTalk func(*Talk)
	// Log 记谁开始说话；nil 不记。
	Log *slog.Logger
}

// Talk 是终点这一侧的一次 talk。
type Talk struct {
	Caller string // 起点的机器 ID
	// Session 是本机给订阅方的会话（Profile 为 "peer/<对方 ID>"）。它不调模型，只转发对方发来的字幕。
	Session *engine.Session
}

// Serve 处理一条已通过握手的 talk 连接，返回时连接已关闭。ctx 是这条连接的生命周期
// （nodegw 让它跟着凭证到期和撤销走，断开原因见 context.Cause）。
func (v *Viewer) Serve(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant) error {
	caller := sc.Caller().ID
	var h hello
	err := strict(sc.Request().Params, &h)
	if err == nil && !h.Model {
		err = fmt.Errorf("%w：本机不替对方调模型", node.ErrDenied)
	}
	if err != nil {
		sc.Reject(err)
		return err
	}
	w, _ := json.Marshal(offer{Target: v.Target})
	// 读写不用 ctx：WebSocket 在读写的 ctx 取消时直接关连接，被撤销时就发不出带原因的 done 了。
	// 改由 receive 在 ctx 取消时自己收尾。
	io := context.WithoutCancel(ctx)
	welcome, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(welcome, node.Welcome{Talk: w})
	cancel()
	if err != nil {
		sc.Close()
		return err
	}
	tc := sc.Talk()
	defer tc.Close()
	if err = waitStart(ctx, io, tc); err == nil {
		err = v.receive(ctx, io, tc, ten, caller)
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause // 撤销、凭证到期……
	}
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tc.SendDone(sctx, err, nil)
	return err
}

func waitStart(ctx, io context.Context, tc *node.TalkConn) error {
	timer := time.AfterFunc(startTimeout, func() { tc.Close() })
	defer timer.Stop()
	stop := context.AfterFunc(ctx, func() { tc.Close() })
	defer stop()
	m, err := tc.Recv(io)
	switch {
	case err != nil:
		return err
	case m.Done:
		return fmt.Errorf("peergw: 对方还没开始就结束：%w", errOr(m.Err, node.ErrClosed))
	case m.JSON == nil:
		return fmt.Errorf("%w：start 之前不该有别的", ErrProtocol)
	}
	return parseStart(m.JSON)
}

// receive 把对方发来的字幕交给本机的订阅方，直到任何一边结束。
func (v *Viewer) receive(ctx, io context.Context, tc *node.TalkConn, ten *engine.Tenant, caller string) error {
	in := &captions{msgs: make(chan node.TalkMsg, 256)}
	s, err := ten.OpenModel(ctx, engine.AdHocModel{Name: "peer/" + caller, Driver: "peer-relay", Model: in},
		engine.OpenOptions{Mode: contract.Duplex, Caller: caller})
	if err != nil {
		return err
	}
	if v.Log != nil {
		v.Log.Info("peer talk", "caller", caller)
	}
	if v.OnTalk != nil {
		v.OnTalk(&Talk{Caller: caller, Session: s})
	}
	go func() {
		defer close(in.msgs)
		for {
			m, err := tc.Recv(io)
			if err != nil {
				in.err = fmt.Errorf("%w：%v", node.ErrClosed, err)
				return
			}
			select {
			case in.msgs <- m:
			case <-s.Done():
				return
			}
			if m.Done {
				return
			}
		}
	}()
	s.Start()
	<-s.Done()
	if err := s.Err(); !errors.Is(err, context.Canceled) {
		return err
	}
	return errors.New("peergw: 本机停止了接收")
}

// captions 是本机给订阅方的会话背后的「模型」：不调任何东西，只把对方发来的文字帧原样交出去。
type captions struct {
	msgs chan node.TalkMsg
	err  error // 连接断开的原因，close(msgs) 之前写好
}

func (*captions) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}} // 不直连厂商，不声明上游和输入
}

func (c *captions) Run(ctx context.Context, call contract.Call) error {
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx) // 撤销、到期的原因订阅方也看得到
		case m, ok := <-c.msgs:
			switch {
			case !ok:
				return c.err
			case m.Done:
				return m.Err
			case m.End: // 输入结束；真正结束看 done
			case m.Frame != nil && m.Frame.Kind == contract.KindText:
				if err := call.Out.Put(ctx, *m.Frame); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%w：这里只收字幕，不收语音，也不代调模型", ErrProtocol)
			}
		}
	}
}
