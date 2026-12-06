// Package streamws 让流协议跑在 WebSocket 上：经中继转发、浏览器订阅都走它。
//
// 一条 WebSocket 连接就是一条 stream.Conn，每条二进制消息就是一条协议消息。
// 鉴权全在流协议里（凭证 + 身份证明），这一层不认 cookie、不认 HTTP 头里的令牌。
package streamws

import (
	"context"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/stream"
)

// Options 是 Handler 的配置。
type Options struct {
	// Origins：允许跨源连接的浏览器来源（如 "https://app.example.org"）。
	// 默认只放行同源；非浏览器客户端不带 Origin，不受影响。
	Origins []string
}

// Handler 返回一个 http.Handler：每个 WebSocket 连接交给 h.Serve。
func Handler(h *stream.Host, o Options) http.Handler {
	pats := make([]string, len(o.Origins))
	for i, s := range o.Origins {
		pats[i] = strings.TrimRight(s, "/")
	}
	opts := &websocket.AcceptOptions{OriginPatterns: pats}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, opts)
		if err != nil {
			return
		}
		c.SetReadLimit(stream.MaxMessage + 1)
		// hijack 之后 r.Context() 只在 handler 返回时取消；断开靠读错误发现。
		_ = h.Serve(r.Context(), Wrap(c))
	})
}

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
			// 协议只用二进制消息；文本消息说明对端不是流协议客户端。
			w.c.Close(websocket.StatusUnsupportedData, "binary only")
			return nil, stream.ErrBadRequest
		}
		return b, nil
	}
}

func (w *conn) Close() error { return w.c.Close(websocket.StatusNormalClosure, "") }
