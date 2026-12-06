package streamws

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// 所有者在自己内核里发布，经 WebSocket 转发到中继；bob 连中继订阅。
// 中继只有所有者公钥，看到的全是密文。
func TestRelayOverWebSocket(t *testing.T) {
	owner, _ := stream.NewIdentity()
	bob, _ := stream.NewIdentity()
	home := stream.NewHost(stream.HostOptions{})
	defer home.Close()
	relay := stream.NewHost(stream.HostOptions{Relay: true})
	defer relay.Close()
	srv := httptest.NewServer(Handler(relay, Options{}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx := context.Background()
	p, _ := home.Publish(owner, stream.PublishOptions{})
	fc, err := Dial(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	go p.Forward(ctx, fc, stream.ForwardOptions{})
	waitFor(t, func() bool { return relay.Streams() == 1 })

	tok, _ := p.Issue(stream.Caveats{Rights: stream.RightSubscribe, NotAfter: time.Now().Add(time.Hour)})
	c, err := Dial(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	s, err := stream.Subscribe(ctx, c, stream.SubscribeOptions{Token: tok.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitFor(t, func() bool { return p.Members() == 1 })
	p.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: "text/plain", Data: []byte("经中继")})
	select {
	case f := <-s.C():
		if string(f.Data) != "经中继" {
			t.Fatalf("收到 %q", f.Data)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("等帧超时：%v", s.Err())
	}

	// 权限不足的拒绝原因穿过 WebSocket 送到。
	c2, _ := Dial(ctx, url)
	if _, err := stream.NewUplink(ctx, c2, stream.UplinkOptions{Token: tok.String()}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("订阅凭证去发布：%v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等待超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
