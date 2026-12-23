package node

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// 握手之后，两边对等地收发这几种东西，没有谁只读谁只写：
//
//	talk   控制消息（JSON），内容由上层定义
//	frame  一帧（二进制，同调用）
//	end    这一方的输入结束
//	done   这一方结束（附错误和用量）

// TalkConn 是握手之后的连接。Send* 可以并发调用；Recv 不可并发。
type TalkConn struct {
	conn  stream.Conn
	sendM sync.Mutex
	buf   []byte
}

// Talk 返回握手之后的连接（服务端在 Welcome 之后调）。
func (s *ServerConn) Talk() *TalkConn { return &TalkConn{conn: s.conn} }

// Talk 返回握手之后的连接（调用方在 Open 成功之后调）。
func (c *ClientCall) Talk() *TalkConn { return &TalkConn{conn: c.conn} }

// TalkMsg 是收到的一条消息，下面几项恰好有一项有值。
type TalkMsg struct {
	JSON  json.RawMessage // talk 控制消息
	Frame *contract.Frame
	End   bool
	// Done：对方结束了（含对方以 error 消息拒绝），结束原因见 Err，用量见 Usage。
	Done  bool
	Err   error
	Usage *contract.Usage
}

// SendJSON 发一条控制消息。
func (t *TalkConn) SendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if 1+len(b) > stream.MaxMessage {
		return stream.ErrTooLarge
	}
	t.sendM.Lock()
	defer t.sendM.Unlock()
	return t.conn.Send(ctx, append([]byte{msgTalk}, b...))
}

// SendFrame 发一帧。
func (t *TalkConn) SendFrame(ctx context.Context, f contract.Frame) error {
	t.sendM.Lock()
	defer t.sendM.Unlock()
	var err error
	t.buf, err = sendFrame(ctx, t.conn, t.buf, f)
	return err
}

// SendEnd 声明这一方的输入结束。
func (t *TalkConn) SendEnd(ctx context.Context) error {
	t.sendM.Lock()
	defer t.sendM.Unlock()
	return t.conn.Send(ctx, []byte{msgEnd})
}

// SendDone 告诉对方这一方结束了（附错误和用量）。不关连接：要断开再调 Close。
func (t *TalkConn) SendDone(ctx context.Context, err error, usage *contract.Usage) error {
	b, merr := json.Marshal(doneMsg{Error: toWire(err), Usage: usage})
	if merr != nil {
		return merr
	}
	t.sendM.Lock()
	defer t.sendM.Unlock()
	return t.conn.Send(ctx, append([]byte{msgDone}, b...))
}

// Recv 读下一条消息。连接断了返回错误。
func (t *TalkConn) Recv(ctx context.Context) (TalkMsg, error) {
	for {
		msg, err := t.conn.Recv(ctx)
		if err != nil {
			return TalkMsg{}, err
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case msgTalk:
			if !json.Valid(msg[1:]) {
				return TalkMsg{}, fmt.Errorf("%w：talk 消息不是 JSON", ErrBadRequest)
			}
			return TalkMsg{JSON: json.RawMessage(msg[1:])}, nil
		case msgFrame:
			f, err := stream.DecodeFrame(msg[1:])
			if err != nil {
				return TalkMsg{}, fmt.Errorf("%w：%v", ErrBadRequest, err)
			}
			return TalkMsg{Frame: &f}, nil
		case msgEnd:
			return TalkMsg{End: true}, nil
		case msgDone:
			var d doneMsg
			if err := decodeJSON(msg[1:], &d); err != nil {
				return TalkMsg{}, err
			}
			return TalkMsg{Done: true, Err: fromWire(d.Error), Usage: d.Usage}, nil
		case msgError:
			return TalkMsg{Done: true, Err: remoteErr(msg[1:])}, nil
		default:
			return TalkMsg{}, fmt.Errorf("%w：talk 里出现未知消息 %d", ErrBadRequest, msg[0])
		}
	}
}

// Close 断开。
func (t *TalkConn) Close() error { return t.conn.Close() }
