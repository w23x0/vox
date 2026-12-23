package nodegw

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

type fixture struct {
	srv      *Server
	b, a, c  *stream.Identity
	revoked  *stream.Revocations
	tampered string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ids := make([]*stream.Identity, 3)
	for i := range ids {
		id, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	f := &fixture{
		b: ids[0], a: ids[1], c: ids[2], revoked: stream.NewRevocations(),
	}
	f.srv = &Server{Identity: f.b, Revoked: f.revoked.Revoked}
	// 上层：握手通过后就等着，被断开时把原因告诉对方。
	f.srv.Flow = func(ctx context.Context, sc *node.ServerConn) error {
		if err := sc.Welcome(ctx, node.Welcome{}); err != nil {
			sc.Close()
			return err
		}
		tc := sc.Talk()
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = tc.SendDone(sctx, context.Cause(ctx), nil)
		return tc.Close()
	}
	return f
}

func (f *fixture) issue(t *testing.T, c stream.Caveats) *stream.Token {
	t.Helper()
	if c.Rights == 0 {
		c.Rights = stream.RightFlow
	}
	if c.NotAfter.IsZero() {
		c.NotAfter = time.Now().Add(time.Hour)
	}
	if c.Holder == nil {
		c.Holder = f.a.PublicKey()
	}
	tok, err := stream.Issue(f.b, stream.NodeAddr(f.b.PublicKey()), c)
	if err == nil {
		tok, err = tok.Seal()
	}
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// open 在一条内存管道上发起请求，返回客户端的握手结果。
func (f *fixture) open(t *testing.T, who *stream.Identity, tok *stream.Token, req node.Request) (*node.ClientCall, error) {
	t.Helper()
	cc, sc := stream.Pipe()
	go f.srv.Serve(context.Background(), sc)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	s := f.tampered
	if tok != nil {
		s = tok.String()
	}
	return node.Open(ctx, cc, node.DialOptions{Identity: who, Token: s}, req)
}

var flow = node.Request{Op: node.OpFlow}

func TestRejections(t *testing.T) {
	f := newFixture(t)
	other, _ := stream.NewIdentity()
	foreign, _ := stream.Issue(other, stream.NodeAddr(other.PublicKey()), stream.Caveats{Rights: stream.RightFlow, NotAfter: time.Now().Add(time.Hour)})
	// 改动凭证里的一个字节：签名对不上（或干脆解析不了），都是 ErrBadToken。
	raw := []byte(f.issue(t, stream.Caveats{}).String())
	raw[len(raw)/2] ^= 1
	if raw[len(raw)/2] == '.' || raw[len(raw)/2] < '0' {
		raw[len(raw)/2] = 'A'
	}
	f.tampered = string(raw)
	revoked := f.issue(t, stream.Caveats{Holder: f.a.PublicKey()})
	ids := revoked.IDs()
	f.revoked.Revoke(ids[len(ids)-1], time.Now().Add(time.Hour))
	for _, tc := range []struct {
		name string
		who  *stream.Identity
		tok  *stream.Token
		req  node.Request
		want error
	}{
		{"session-only token", f.a, f.issue(t, stream.Caveats{Rights: stream.RightSession}), flow, stream.ErrForbidden},
		{"signed by another node", f.a, foreign, flow, stream.ErrWrongStream},
		{"tampered token", f.a, nil, flow, stream.ErrBadToken},
		{"expired", f.a, f.issue(t, stream.Caveats{NotBefore: time.Now().Add(-3 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}), flow, stream.ErrExpired},
		{"revoked", f.a, revoked, flow, stream.ErrRevoked},
		{"wrong holder", f.c, f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}), flow, stream.ErrHolder},
		{"unknown op", f.a, f.issue(t, stream.Caveats{}), node.Request{Op: "talk"}, node.ErrBadRequest},
	} {
		_, err := f.open(t, tc.who, tc.tok, tc.req)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	// 上层没接这种操作：入口什么都不接。
	f.srv.Flow = nil
	if _, err := f.open(t, f.a, f.issue(t, stream.Caveats{}), flow); !errors.Is(err, node.ErrBadRequest) {
		t.Errorf("no handler: err = %v", err)
	}
}

// 进行中的长连接：撤销凭证或 Admit 改口后，Recheck 立即断开它，对方从 done 里看到原因；
// Admit 不放行的新连接以 ErrDenied 拒绝；Active 列出进行中的对方。
func TestRecheckCutsLiveCalls(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	allowed := map[string]bool{f.a.ID(): true}
	f.srv.Admit = func(c node.Caller, _ node.Request) error {
		mu.Lock()
		defer mu.Unlock()
		if !allowed[c.ID] {
			return errors.New("不在名单里")
		}
		return nil
	}

	// 不在名单里的机器：凭证本身没问题，也被拒。
	if _, err := f.open(t, f.c, f.issue(t, stream.Caveats{Holder: f.c.PublicKey()}), flow); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("unlisted: %v", err)
	}

	open := func(tok *stream.Token) *node.ClientCall {
		call, err := f.open(t, f.a, tok, flow)
		if err != nil {
			t.Fatal(err)
		}
		return call
	}
	// finish 读到对方的 done，返回断开原因。
	finish := func(call *node.ClientCall) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tc := call.Talk()
		for {
			m, err := tc.Recv(ctx)
			if err != nil {
				return err
			}
			if m.Done {
				return m.Err
			}
		}
	}

	// 1) 移出名单（Admit 改口）
	call := open(f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}))
	if act := f.srv.Active(); len(act) != 1 || act[0].Caller != f.a.ID() {
		t.Fatalf("active = %+v", act)
	}
	if n := f.srv.Recheck(); n != 0 {
		t.Fatalf("nothing changed but cut %d", n)
	}
	mu.Lock()
	allowed[f.a.ID()] = false
	mu.Unlock()
	if n := f.srv.Recheck(); n != 1 {
		t.Fatalf("cut %d, want 1", n)
	}
	if err := finish(call); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("after unlisting: %v", err)
	}

	// 2) 撤销凭证
	mu.Lock()
	allowed[f.a.ID()] = true
	mu.Unlock()
	tok := f.issue(t, stream.Caveats{Holder: f.a.PublicKey()})
	call = open(tok)
	ids := tok.IDs()
	f.revoked.Revoke(ids[len(ids)-1], time.Now().Add(time.Hour))
	if n := f.srv.Recheck(); n != 1 {
		t.Fatalf("cut %d, want 1", n)
	}
	if err := finish(call); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("after revoke: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(f.srv.Active()) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if act := f.srv.Active(); len(act) != 0 {
		t.Fatalf("still active: %+v", act)
	}
}
