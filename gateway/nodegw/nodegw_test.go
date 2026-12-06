package nodegw

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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
