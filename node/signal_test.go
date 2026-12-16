package node

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/stream"
)

func TestRendezvousRevocationAndExpiry(t *testing.T) {
	for _, why := range []string{"revoked", "expired"} {
		t.Run(why, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client, token := talkPair(t, stream.RightSignal)
				tok, err := stream.ParseToken(token)
				if err != nil {
					t.Fatal(err)
				}
				rev := stream.NewRevocations()
				r := NewRendezvous(AcceptOptions{Identity: server, Revoked: rev.Revoked})
				a, b := stream.Pipe()
				done := make(chan error, 1)
				go func() { done <- r.Serve(t.Context(), b) }()
				call, err := Open(t.Context(), a, DialOptions{Identity: client, Token: token}, Request{Op: OpRegister})
				if err != nil {
					t.Fatal(err)
				}
				defer call.Close()
				synctest.Wait()
				if !r.Online(client.ID()) {
					t.Fatal("not registered")
				}
				if call.Welcome.NotAfter != tok.NotAfter().Unix() {
					t.Fatal("clock skew applied to signal grant")
				}
				if why == "revoked" {
					rev.Revoke(tok.IDs()[0], tok.NotAfter())
					if n := r.Recheck(); n != 1 {
						t.Fatalf("cut %d", n)
					}
				} else {
					time.Sleep(time.Until(tok.NotAfter()))
				}
				synctest.Wait()
				if r.Online(client.ID()) {
					t.Fatal("still online")
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if r.Recheck() != 0 {
					t.Fatal("active registration leaked")
				}
				a, b = stream.Pipe()
				go func() { done <- r.Serve(t.Context(), b) }()
				_, err = Open(t.Context(), a, DialOptions{Identity: client, Token: token}, Request{Op: OpRegister})
				want := stream.ErrRevoked
				if why == "expired" {
					want = stream.ErrExpired
				}
				if !errors.Is(err, want) {
					t.Fatalf("reconnected with invalid grant %v", err)
				}
				<-done
			})
		})
	}
}

// 模拟注册者已读到成功应答，但服务端还未从 Send 返回。
type holdWelcome struct {
	stream.Conn
	release <-chan struct{}
}

func (c holdWelcome) Send(ctx context.Context, msg []byte) error {
	if err := c.Conn.Send(ctx, msg); err != nil {
		return err
	}
	if len(msg) > 0 && msg[0] == msgWelcome {
		select {
		case <-c.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestRendezvousRevokesPendingOffer(t *testing.T) {
	server, listener, token := talkPair(t, stream.RightSignal)
	caller, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	grant, err := stream.Issue(server, stream.NodeAddr(server.PublicKey()), stream.Caveats{Rights: stream.RightSignal, Holder: caller.PublicKey(), NotAfter: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	rev := stream.NewRevocations()
	r := NewRendezvous(AcceptOptions{Identity: server, Revoked: rev.Revoked})
	a, b := stream.Pipe()
	release := make(chan struct{})
	go func() { _ = r.Serve(ctx, holdWelcome{b, release}) }()
	ready := make(chan bool)
	reached := make(chan bool)
	go func() {
		_ = Register(ctx, a, DialOptions{Identity: listener, Token: token}, func(ctx context.Context, from string, offer []byte) ([]byte, error) {
			close(reached)
			<-ctx.Done()
			return nil, ctx.Err()
		}, func() { close(ready) })
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("register timeout")
	}
	if !r.Online(listener.ID()) {
		t.Fatal("注册方已收到成功应答，服务端还找不到它")
	}
	close(release)
	sender, c := stream.Pipe()
	go func() { _ = r.Serve(ctx, c) }()
	done := make(chan error, 1)
	go func() {
		_, err := Connect(ctx, sender, DialOptions{Identity: caller, Token: grant.String()}, listener.ID(), []byte("offer"))
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("offer 未送达就已结束 %v", err)
	case <-ctx.Done():
		t.Fatal("offer timeout")
	}
	rev.Revoke(grant.IDs()[0], grant.NotAfter())
	if n := r.Recheck(); n != 1 {
		t.Fatal(n)
	}
	select {
	case err := <-done:
		if err == nil || !r.Online(listener.ID()) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("offer did not stop")
	}
}
