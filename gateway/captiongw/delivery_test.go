package captiongw_test

import (
	"context"
	"errors"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 模拟 WebSocket 已把预览写到对端，Write 还没有返回的时刻。
// 这时若直接取消写入，WebSocket 会把接收连接一起关掉，发不出结束原因。
type pendingWrite struct {
	stream.Conn
	release chan struct{}
	started chan context.Context
}

func (c *pendingWrite) Send(ctx context.Context, msg []byte) error {
	if err := c.Conn.Send(ctx, msg); err != nil {
		return err
	}
	if len(msg) > 1 {
		if f, err := stream.DecodeFrame(msg[1:]); err == nil && f.Codec == contract.CodecCaption {
			c.started <- ctx
			<-c.release
			if ctx.Err() != nil {
				c.Close()
				return ctx.Err()
			}
		}
	}
	return nil
}

func TestRevocationDuringPreviewWrite(t *testing.T) {
	for _, tc := range []struct {
		name               string
		voice, cutReceiver bool
	}{
		{"translation", true, false},
		{"forward", false, false},
		{"receiver", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.translator(fakeTenant(t, "hold"), servicePolicy(), true)
			client, server := stream.Pipe()
			block := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-block:
				default:
					close(block)
				}
			})
			started := make(chan context.Context, 1)
			go func() { _ = f.srv.Serve(f.ctx, &pendingWrite{Conn: server, release: block, started: started}) }()
			receiver := f.issue(f.route, f.b)
			b, err := captiongw.Open(f.ctx, client, node.DialOptions{Identity: f.b, Token: receiver.String()})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			var token *stream.Token
			if tc.voice {
				o, opt := f.translation(routing.Service)
				token, _ = stream.ParseToken(o.Token)
				a := f.start(o, opt)
				if err := a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
					t.Fatal(err)
				}
			} else {
				token = f.issue(f.route, f.a)
				a := f.open(f.a, token)
				defer a.Close()
				if err := a.Send(f.ctx, contract.Caption{Role: contract.CaptionTarget, ID: "one", Text: "ok"}); err != nil {
					t.Fatal(err)
				}
			}
			if c, err := b.Recv(f.ctx); err != nil || c.Final {
				t.Fatal(c, err)
			}
			var writing context.Context
			select {
			case writing = <-started:
			case <-f.ctx.Done():
				t.Fatal(f.ctx.Err())
			}
			if tc.cutReceiver {
				token = receiver
			}
			f.rev.Revoke(token.IDs()[0], token.NotAfter())
			if cut := f.srv.Recheck(); cut != 1 {
				t.Fatal(cut)
			}
			close(block)
			if tc.cutReceiver {
				if !errors.Is(context.Cause(writing), stream.ErrRevoked) {
					t.Fatal("receiver no longer authorized but write was not canceled", context.Cause(writing))
				}
				return
			}
			if got, err := b.Recv(f.ctx); !errors.Is(err, node.ErrOffline) {
				t.Fatalf("expected offline after preview, got %+v %v", got, err)
			}
		})
	}
}
