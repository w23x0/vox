package streamrtc

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/stream"
)

func loopbackOnly(se *webrtc.SettingEngine) {
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
}

func TestLinkRoundTripAndLargeMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := Config{Settings: loopbackOnly}
	var srvLink *Link
	cliLink, err := DialLink(ctx, cfg, func(sctx context.Context, offer []byte) ([]byte, error) {
		var ans []byte
		var err error
		srvLink, ans, err = AcceptLink(sctx, cfg, offer, func(c stream.Conn) {
			defer c.Close()
			for {
				msg, err := c.Recv(ctx)
				if err != nil {
					return
				}
				if err := c.Send(ctx, msg); err != nil {
					return
				}
			}
		})
		return ans, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cliLink.Close()
	defer srvLink.Close()

	c, err := cliLink.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	for _, payload := range [][]byte{[]byte("hello-rtc"), bytes.Repeat([]byte("a"), 32<<10)} {
		if err := c.Send(ctx, payload); err != nil {
			t.Fatal(err)
		}
		got, err := c.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("回环内容不一致：len %d vs %d", len(got), len(payload))
		}
	}
}
