package nodegw

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"

	_ "github.com/w23x0/Vox/drivers/echo"
)

type fixture struct {
	srv       *Server
	b, a, c   *stream.Identity
	revokeLog string
	tampered  string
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
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo":   {Driver: "echo", Config: json.RawMessage(`{"upstream":"p/x","usage":{"input_tokens":3}}`)},
		"secret": {Driver: "echo"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "revoked")
	return &fixture{
		srv: &Server{Tenant: ten, Identity: ids[0], Revoked: NewRevocationFile(path).Revoked},
		b:   ids[0], a: ids[1], c: ids[2], revokeLog: path,
	}
}

func (f *fixture) issue(t *testing.T, c stream.Caveats) *stream.Token {
	t.Helper()
	if c.Rights == 0 {
		c.Rights = stream.RightCall
	}
	if c.NotAfter.IsZero() {
		c.NotAfter = time.Now().Add(time.Hour)
	}
	tok, err := stream.Issue(f.b, stream.NodeAddr(f.b.PublicKey()), c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// call 在一条内存管道上发起调用，返回节点那边 Serve 的错误和客户端的握手结果。
func (f *fixture) call(t *testing.T, who *stream.Identity, tok *stream.Token, req node.Request) (*node.ClientCall, error) {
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

func TestCallThroughNode(t *testing.T) {
	f := newFixture(t)
	tok := f.issue(t, stream.Caveats{Holder: f.a.PublicKey(), Scope: []string{"echo"}})
	call, err := f.call(t, f.a, tok, node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	if call.Welcome.Spec == nil || call.Welcome.Spec.Upstream != "p/x" || call.Welcome.Route.Security != contract.SecurityDirect {
		t.Fatalf("welcome = %+v", call.Welcome)
	}
	ctx := context.Background()
	if err := call.Send(ctx, contract.Text("你好")); err != nil {
		t.Fatal(err)
	}
	if err := call.End(ctx); err != nil {
		t.Fatal(err)
	}
	var text string
	var ended bool
	for {
		fr, err := call.Recv(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case fr.Kind == contract.KindText:
			text += string(fr.Data)
		case fr.IsControl(contract.CtlTurnEnd):
			ended = true
		}
	}
	u, err := call.Result()
	if err != nil || text != "你好" || !ended || u == nil || u.InputTokens != 3 {
		t.Fatalf("text %q ended %v usage %+v err %v", text, ended, u, err)
	}
}

func TestRejections(t *testing.T) {
	f := newFixture(t)
	other, _ := stream.NewIdentity()
	foreign, _ := stream.Issue(other, stream.NodeAddr(other.PublicKey()), stream.Caveats{Rights: stream.RightCall, NotAfter: time.Now().Add(time.Hour)})
	// 改动凭证里的一个字节：签名对不上（或干脆解析不了），都是 ErrBadToken。
	raw := []byte(f.issue(t, stream.Caveats{}).String())
	raw[len(raw)/2] ^= 1
	if raw[len(raw)/2] == '.' || raw[len(raw)/2] < '0' {
		raw[len(raw)/2] = 'A'
	}
	f.tampered = string(raw)
	revoked := f.issue(t, stream.Caveats{Holder: f.a.PublicKey()})
	ids := revoked.IDs()
	if err := AppendRevocation(f.revokeLog, ids[len(ids)-1], "测试"); err != nil {
		t.Fatal(err)
	}
	call := node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Unary}
	for _, tc := range []struct {
		name string
		who  *stream.Identity
		tok  *stream.Token
		req  node.Request
		want error
	}{
		{"unpermitted profile", f.a, f.issue(t, stream.Caveats{Scope: []string{"echo"}}), node.Request{Op: node.OpCall, Profile: "secret", Mode: contract.Unary}, stream.ErrForbidden},
		{"subscribe-only token", f.a, f.issue(t, stream.Caveats{Rights: stream.RightSubscribe}), call, stream.ErrForbidden},
		{"signed by another node", f.a, foreign, call, stream.ErrWrongStream},
		{"tampered token", f.a, nil, call, stream.ErrBadToken},
		{"expired", f.a, f.issue(t, stream.Caveats{NotBefore: time.Now().Add(-3 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}), call, stream.ErrExpired},
		{"revoked", f.a, revoked, call, stream.ErrRevoked},
		{"wrong holder", f.c, f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}), call, stream.ErrHolder},
		{"unknown profile", f.a, f.issue(t, stream.Caveats{}), node.Request{Op: node.OpCall, Profile: "nope", Mode: contract.Unary}, node.ErrUnknownProfile},
	} {
		_, err := f.call(t, tc.who, tc.tok, tc.req)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestDescribeAndBadInput(t *testing.T) {
	f := newFixture(t)
	tok := f.issue(t, stream.Caveats{})
	cc, sc := stream.Pipe()
	go f.srv.Serve(context.Background(), sc)
	w, err := node.Describe(context.Background(), cc, node.DialOptions{Identity: f.a, Token: tok.String()}, "echo")
	if err != nil || w.Spec == nil || w.Spec.Upstream != "p/x" || w.Route.Security != contract.SecurityDirect {
		t.Fatalf("describe: %+v %v", w, err)
	}

	// 上游参数错：错误分类跨过节点后还在。
	call, err := f.call(t, f.a, tok, node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Unary, Params: json.RawMessage(`{"max_tokens":"x"}`)})
	if err != nil {
		t.Fatal(err)
	}
	_ = call.End(context.Background())
	for {
		if _, err := call.Recv(context.Background()); err != nil {
			break
		}
	}
	if _, err := call.Result(); !errors.Is(err, contract.ErrBadInput) {
		t.Fatalf("result = %v, want ErrBadInput", err)
	}
}

func TestRevocationFileReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r")
	r := NewRevocationFile(path)
	var id stream.TokenID
	id[0] = 7
	if r.Revoked(id) {
		t.Fatal("empty list revoked something")
	}
	if err := AppendRevocation(path, id, "x"); err != nil {
		t.Fatal(err)
	}
	r.checked = time.Time{} // 跳过每秒一次的节流
	if !r.Revoked(id) {
		t.Fatal("not reloaded")
	}
	// 文件写坏了：保留旧名单。
	os.WriteFile(path, []byte("zz\n"), 0o600)
	future := time.Now().Add(time.Minute)
	os.Chtimes(path, future, future)
	r.checked = time.Time{}
	if !r.Revoked(id) {
		t.Fatal("bad file cleared the list")
	}
	if _, err := ReadRevocations(path); err == nil {
		t.Fatal("bad line accepted")
	}
}

// 进行中的长会话：撤销凭证或 Admit 改口后，Recheck 立即断开它，对方从 done 里看到原因；
// Admit 不放行的新调用以 ErrDenied 拒绝；Active 列出进行中的调用方；TenantFunc 每次现取租户。
func TestRecheckCutsLiveCalls(t *testing.T) {
	f := newFixture(t)
	ten := f.srv.Tenant
	f.srv.Tenant = nil
	f.srv.TenantFunc = func() (*engine.Tenant, error) { return ten, nil }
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
	if _, err := f.call(t, f.c, f.issue(t, stream.Caveats{Holder: f.c.PublicKey()}), node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Duplex}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("unlisted: %v", err)
	}

	open := func(tok *stream.Token) *node.ClientCall {
		call, err := f.call(t, f.a, tok, node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Duplex})
		if err != nil {
			t.Fatal(err)
		}
		return call
	}
	finish := func(call *node.ClientCall) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			if _, err := call.Recv(ctx); err != nil {
				_, res := call.Result()
				if err != io.EOF && res == nil {
					return err
				}
				return res
			}
		}
	}

	// 1) 移出名单（Admit 改口）
	call := open(f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}))
	if act := f.srv.Active(); len(act) != 1 || act[0].Caller != f.a.ID() || act[0].Profile != "echo" {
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
	if err := AppendRevocation(f.revokeLog, ids[len(ids)-1], ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // 撤销名单每秒最多重读一次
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

	// 3) 租户暂时没有（App 一把密钥都没填）：以「没有路线」拒绝。
	f.srv.TenantFunc = func() (*engine.Tenant, error) { return nil, errors.New("还没填密钥") }
	if _, err := f.call(t, f.a, f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}), node.Request{Op: node.OpCall, Profile: "echo", Mode: contract.Unary}); !errors.Is(err, node.ErrNoRoute) {
		t.Fatalf("no tenant: %v", err)
	}
}

// list：凭证限了范围的只列范围内的；不限的列全部；带了 profile 的 list 是坏请求。
func TestList(t *testing.T) {
	f := newFixture(t)
	list := func(tok *stream.Token) ([]node.Profile, error) {
		cc, sc := stream.Pipe()
		go f.srv.Serve(context.Background(), sc)
		return node.List(context.Background(), cc, node.DialOptions{Identity: f.a, Token: tok.String()})
	}
	ps, err := list(f.issue(t, stream.Caveats{Holder: f.a.PublicKey()}))
	if err != nil || len(ps) != 2 || ps[0].Name != "echo" || ps[1].Name != "secret" || ps[0].Spec == nil || ps[0].Spec.Upstream != "p/x" {
		t.Fatalf("不限范围：%+v %v", ps, err)
	}
	if ps[0].Route.Security != contract.SecurityDirect {
		t.Fatalf("路线：%+v", ps[0].Route)
	}
	ps, err = list(f.issue(t, stream.Caveats{Holder: f.a.PublicKey(), Scope: []string{"echo"}}))
	if err != nil || len(ps) != 1 || ps[0].Name != "echo" {
		t.Fatalf("限 echo：%+v %v", ps, err)
	}
	if _, err := f.call(t, f.a, f.issue(t, stream.Caveats{}), node.Request{Op: node.OpList, Profile: "echo"}); err == nil {
		t.Fatal("带 profile 的 list 应被拒")
	}
}
