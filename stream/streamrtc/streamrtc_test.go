package streamrtc

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

var local = Config{Settings: func(se *webrtc.SettingEngine) {
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
}}

// 两个「内核」点对点直连：bob 用机器身份订阅加密流，所有者把密钥包给他；
// 然后撤销，bob 被断开且收到的是「已撤销」而不是笼统的连接断开。
func TestPeerToPeer(t *testing.T) {
	owner, _ := stream.NewIdentity()
	bob, _ := stream.NewIdentity()
	h := stream.NewHost(stream.HostOptions{})
	defer h.Close()
	srv := httptest.NewServer(Handler(h, local))
	defer srv.Close()
	p, err := h.Publish(owner, stream.PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := p.Issue(stream.Caveats{Rights: stream.RightSubscribe, NotAfter: time.Now().Add(time.Hour), Holder: bob.PublicKey()})

	ctx := context.Background()
	c, err := Dial(ctx, srv.URL, local)
	if err != nil {
		t.Fatal(err)
	}
	s, err := stream.Subscribe(ctx, c, stream.SubscribeOptions{Token: tok.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitFor(t, func() bool { return p.Members() == 1 })
	big := make([]byte, 32<<10) // 接近单条消息上限，确认大消息能过 DataChannel
	for i := range big {
		big[i] = byte(i)
	}
	p.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: "text/plain", Data: []byte("直连")})
	p.Put(ctx, contract.Frame{Kind: contract.KindImage, Codec: "image/raw", Data: big})
	for _, want := range []int{4 + 2, len(big)} {
		select {
		case f := <-s.C():
			if len(f.Data) != want {
				t.Fatalf("收到 %d 字节，想要 %d", len(f.Data), want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("等帧超时：%v", s.Err())
		}
	}

	p.RevokeToken(tok)
	for range s.C() {
	}
	if err := s.Err(); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("撤销后的原因：%v", err)
	}

	// 握手被拒的原因也要穿过 DataChannel 送到。
	c2, err := Dial(ctx, srv.URL, local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Subscribe(ctx, c2, stream.SubscribeOptions{Token: tok.String(), Identity: bob}); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("撤销后重连：%v", err)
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
