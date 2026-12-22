// Package streamws 把 WebSocket 连接适配成 stream.Conn，供节点协议使用。
//
// 每条二进制 WebSocket 消息对应一条协议消息；鉴权在节点协议内完成。
package streamws

import (
	"context"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/stream"
)

// Dial 连上 url（ws:// 或 wss://）。
func Dial(ctx context.Context, url string) (stream.Conn, error) {
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(stream.MaxMessage + 1)
	return Wrap(c), nil
}

// Wrap 把一条 WebSocket 连接包成 stream.Conn。
func Wrap(c *websocket.Conn) stream.Conn { return &conn{c: c} }

// writeGrace 是 ctx 取消后，留给已经开始的一次写入的时间。
const writeGrace = time.Second

type conn struct{ c *websocket.Conn }

func (w *conn) Send(ctx context.Context, msg []byte) error {
	if len(msg) > stream.MaxMessage {
		return stream.ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// websocket 库在写到一半时取消 ctx 会直接关掉整条连接，之后连「为什么结束」都发不出去。
	// 所以没开始写的立即取消，已经开始的这一条给 writeGrace 写完，对端真的卡住才断开。
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(writeGrace):
			cancel()
		case <-wctx.Done():
		}
	})
	defer stop()
	err := w.c.Write(wctx, websocket.MessageBinary, msg)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (w *conn) Recv(ctx context.Context) ([]byte, error) {
	for {
		typ, b, err := w.c.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ != websocket.MessageBinary {
			// 协议只用二进制消息；文本消息说明对端不是节点协议客户端。
			w.c.Close(websocket.StatusUnsupportedData, "binary only")
			return nil, stream.ErrBadRequest
		}
		return b, nil
	}
}

func (w *conn) Close() error { return w.c.Close(websocket.StatusNormalClosure, "") }
