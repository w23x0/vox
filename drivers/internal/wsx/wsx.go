// Package wsx 是几个 WebSocket 上游 driver 共用的小工具。
package wsx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// Msg 是读到的一条消息，或者读错误（之后通道关闭）。
type Msg struct {
	Data []byte
	Err  error
}

// Pump 在后台一直读 conn，把消息送进返回的通道。读出错时把错误作为最后一条送出并关闭通道。
// 这样接收方可以在 select 里同时等消息和定时器（比如静默多久就给字幕定稿）。
// ctx 取消时 goroutine 退出（conn.Read 会因 ctx 返回）。
func Pump(ctx context.Context, conn *websocket.Conn) <-chan Msg {
	ch := make(chan Msg, 16)
	go func() {
		defer close(ch)
		for {
			_, data, err := conn.Read(ctx)
			select {
			case ch <- Msg{Data: data, Err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// ReadError 把读错误整理成可读文本：服务端关闭连接时带上关闭码和原因
// （Gemini 把配额、参数错误都放在关闭原因里）。
func ReadError(vendor string, err error) error {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return fmt.Errorf("%s: connection closed by server: %d %s", vendor, ce.Code, ce.Reason)
	}
	return fmt.Errorf("%s: receive: %w", vendor, err)
}

// DialError 把握手失败整理成可读错误。resp 的 body 最多可读 1 KiB（coder/websocket 的约定），
// 厂商会在里面放 JSON 错误说明。请求头里的密钥不会出现在这里。
func DialError(vendor string, err error, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("%s: connect: %w", vendor, err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("%s: connect: HTTP %d: %s", vendor, resp.StatusCode, strings.TrimSpace(string(body)))
}

// HTTPToWS 把 http(s):// 换成 ws(s)://。
func HTTPToWS(u string) string {
	if rest, ok := strings.CutPrefix(u, "https://"); ok {
		return "wss://" + rest
	}
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return "ws://" + rest
	}
	return u
}
