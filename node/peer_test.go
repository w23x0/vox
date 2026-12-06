package node

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
)

func loopback(se *webrtc.SettingEngine) {
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
}

// echoSignal 是不经常开节点的「牵线」：在本进程里接 offer，对方每条通道收到什么就回什么。signals 记牵线了几次。
func echoSignal(t *testing.T, signals *atomic.Int32) Signal {
	return func(ctx context.Context, offer []byte) ([]byte, error) {
		signals.Add(1)
		l, ans, err := streamrtc.AcceptLink(ctx, streamrtc.Config{Settings: loopback}, offer, func(c stream.Conn) {
			defer c.Close()
			for {
				m, err := c.Recv(context.Background())
				if err != nil {
					return
				}
				if c.Send(context.Background(), m) != nil {
					return
				}
			}
		})
		if err != nil {
			return nil, err
		}
		t.Cleanup(l.Close)
		return ans, nil
	}
}

func roundTrip(ctx context.Context, c stream.Conn, msg string) error {
	defer c.Close()
	if err := c.Send(ctx, []byte(msg)); err != nil {
		return err
	}
	got, err := c.Recv(ctx)
	if err != nil {
		return err
	}
	if string(got) != msg {
		return context.DeadlineExceeded
	}
	return nil
}

// 同一台对方只牵线一次，之后每次在同一条链路上开通道；闲置超过 Idle 后链路关掉，下次重新牵线。
func TestPeerReuseAndIdle(t *testing.T) {
	var signals atomic.Int32
	sig := echoSignal(t, &signals)
	p := &Peer{RTC: streamrtc.Config{Settings: loopback}, Idle: 300 * time.Millisecond}
	t.Cleanup(p.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if !p.Done() {
		t.Fatal("fresh peer should report no link")
	}
	for i := range 3 {
		if err := p.WithConn(ctx, sig, func(c stream.Conn) error { return roundTrip(ctx, c, "hi") }); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	if n := signals.Load(); n != 1 {
		t.Fatalf("signaled %d times, want 1 (link reused)", n)
	}
	// 有通道开着时不算闲置。
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = p.WithConn(ctx, sig, func(c stream.Conn) error {
			close(held)
			<-release
			return roundTrip(ctx, c, "long")
		})
	}()
	<-held
	time.Sleep(700 * time.Millisecond)
	if p.Done() {
		t.Fatal("link closed while a conn was open")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for !p.Done() {
		if time.Now().After(deadline) {
			t.Fatal("idle link never closed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := p.WithConn(ctx, sig, func(c stream.Conn) error { return roundTrip(ctx, c, "again") }); err != nil {
		t.Fatal(err)
	}
	if n := signals.Load(); n != 2 {
		t.Fatalf("signaled %d times after idle close, want 2", n)
	}
}
