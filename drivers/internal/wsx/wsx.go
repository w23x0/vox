// Package wsx 是几个 WebSocket 上游 driver 共用的小工具。
package wsx

import (
	"context"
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
