// Package streamws 把 WebSocket 连接适配成 stream.Conn，供节点协议使用。
//
// 每条二进制 WebSocket 消息对应一条协议消息；鉴权在节点协议内完成。
package streamws

import (
	"context"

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

type conn struct{ c *websocket.Conn }

func (w *conn) Send(ctx context.Context, msg []byte) error {
	if len(msg) > stream.MaxMessage {
		return stream.ErrTooLarge
	}
	return w.c.Write(ctx, websocket.MessageBinary, msg)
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
