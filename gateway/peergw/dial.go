package peergw

import (
	"context"
	"fmt"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// DialRendezvous 经常开节点（url 是它的 /v1/node/signal）牵线，和机器 target 建一条点对点链路（WebRTC），
// 返回链路上的一条连接，交给 Speak。signalToken 是常开节点主人签给本机的牵线凭证。连接关闭时链路一起关。
//
// 直连对方的节点入口时不用它：streamws.Dial(ctx, "ws(s)://对方/v1/node") 就是。
func DialRendezvous(ctx context.Context, url, signalToken string, id *stream.Identity, target string, rtc streamrtc.Config) (stream.Conn, error) {
	l, err := streamrtc.DialLink(ctx, rtc, func(ctx context.Context, offer []byte) ([]byte, error) {
		c, err := streamws.Dial(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("peergw: 连常开节点：%w", err)
		}
		return node.Connect(ctx, c, node.DialOptions{Identity: id, Token: signalToken}, target, offer)
	})
	if err != nil {
		return nil, err
	}
	c, err := l.Open(ctx)
	if err != nil {
		l.Close()
		return nil, err
	}
	return &linkConn{Conn: c, l: l}, nil
}

// linkConn 是独占一条链路的连接：关连接时链路一起关。通道绑定照样透出去（握手要签它，防牵线的人夹在中间）。
type linkConn struct {
	stream.Conn
	l *streamrtc.Link
}

func (c *linkConn) Close() error {
	err := c.Conn.Close()
	c.l.Close()
	return err
}

func (c *linkConn) Binding() []byte {
	if b, ok := c.Conn.(node.Binder); ok {
		return b.Binding()
	}
	return nil
}
