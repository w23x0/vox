package captiongw_test

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 真正走 /v1/node 的握手。服务器没有模型、租户或 talk 入口。
type fixture struct {
	t       *testing.T
	ctx     context.Context
	srv     *nodegw.Server
	rev     *stream.Revocations
	a, b, c *stream.Identity
	route   captiongw.Route
	url     string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	identity := func() *stream.Identity {
		id, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	f := &fixture{t: t, ctx: ctx, a: identity(), b: identity(), c: identity(), rev: stream.NewRevocations()}
	f.route = captiongw.Route{Session: "game-1", Language: "en", From: f.a.ID(), To: f.b.ID()}
	f.srv = &nodegw.Server{Identity: identity(), Revoked: f.rev.Revoked, Caption: new(captiongw.Server).Serve}
	s := httptest.NewServer(nodegw.Handler(f.srv))
	t.Cleanup(s.Close)
	f.url = "ws" + strings.TrimPrefix(s.URL, "http") + nodegw.Path
	return f
}

func (f *fixture) issue(r captiongw.Route, holder *stream.Identity) *stream.Token {
	f.t.Helper()
	tok, err := r.Issue(f.srv.Identity, holder.ID(), time.Now().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return tok
}

func (f *fixture) dial() stream.Conn {
	f.t.Helper()
	c, err := streamws.Dial(f.ctx, f.url)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	return c
}

func (f *fixture) open(id *stream.Identity, tok *stream.Token) *captiongw.Link {
	f.t.Helper()
	l, err := captiongw.Open(f.ctx, f.dial(), node.DialOptions{Identity: id, Token: tok.String()})
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *fixture) raw(id *stream.Identity, tok *stream.Token, req node.Request) (*node.ClientCall, error) {
	return node.Open(f.ctx, f.dial(), node.DialOptions{Identity: id, Token: tok.String()}, req)
}

func (f *fixture) expectEnd(l *captiongw.Link, want error) {
	f.t.Helper()
	if c, err := l.Recv(f.ctx); !errors.Is(err, want) {
		f.t.Fatalf("want %v, got %v with caption %+v", want, err, c)
	}
}

func (f *fixture) drained() {
	f.t.Helper()
	for len(f.srv.Active()) > 0 {
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("active connections: %v", f.srv.Active())
		case <-time.After(time.Millisecond):
		}
	}
}

func TestRelay(t *testing.T) {
	f := setup(t)
	send, recv := f.issue(f.route, f.a), f.issue(f.route, f.b)
	// 同一台服务器、同一会话、同一语言。C 被授权接收另一条流，不能听到给 B 的内容。
	other := f.route
	other.To = f.c.ID()
	c := f.open(f.c, f.issue(other, f.c))
	b := f.open(f.b, recv)
	a := f.open(f.a, send)
	if !a.Sender() || b.Sender() || a.Route() != f.route || b.Route() != f.route {
		t.Fatal("wrong route")
	}
	preview := contract.Caption{ID: "u1", Role: contract.CaptionTarget, Text: "meet", Ref: "source1", Speaker: "speaker1"}
	final := preview
	final.Text, final.Final = "Meet me on the bridge.", true
	if err := b.Send(f.ctx, preview); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal(err)
	}
	if err := a.Send(f.ctx, contract.Caption{ID: "src", Role: contract.CaptionSource, Text: "原文"}); err == nil {
		t.Fatal("source accepted")
	}
	for _, m := range []contract.Caption{preview, final} {
		if err := a.Send(f.ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.End(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []contract.Caption{preview, final} {
		if got, err := b.Recv(f.ctx); err != nil || got != want {
			t.Fatalf("%+v %v", got, err)
		}
	}
	f.expectEnd(b, io.EOF)
	f.expectEnd(a, io.EOF)
	a.Close()
	b.Close()
	// 发给 C 一条标记，C 读到的第一条就应是它，不靠超时猜有没有串流。
	ac := f.open(f.a, f.issue(other, f.a))
	msg := contract.Caption{Role: contract.CaptionTarget, ID: "u1", Text: "only C", Final: true}
	if err := ac.Send(f.ctx, msg); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Recv(f.ctx); err != nil || got != msg {
		t.Fatalf("C got %+v, %v", got, err)
	}
	c.Close()
	f.expectEnd(ac, node.ErrOffline)
	ac.Close()
	f.drained()
}

func TestRevoke(t *testing.T) {
	for _, side := range []string{"receiver", "sender"} {
		t.Run(side, func(t *testing.T) {
			f := setup(t)
			send, recv := f.issue(f.route, f.a), f.issue(f.route, f.b)
			b := f.open(f.b, recv)
			a := f.open(f.a, send)
			if err := a.Send(f.ctx, contract.Caption{Role: contract.CaptionTarget, ID: "1", Text: "preview"}); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Recv(f.ctx); err != nil {
				t.Fatal(err)
			}
			tok, id, cut, peer := recv, f.b, b, a
			if side == "sender" {
				tok, id, cut, peer = send, f.a, a, b
			}
			f.rev.Revoke(tok.IDs()[0], tok.NotAfter())
			if n := f.srv.Recheck(); n != 1 {
				t.Fatalf("cut %d", n)
			}
			// 撤权后，即使在途的连接还允许写，定稿也不能到 B。
			_ = a.Send(f.ctx, contract.Caption{Role: contract.CaptionTarget, ID: "1", Text: "late final", Final: true})
			f.expectEnd(cut, stream.ErrRevoked)
			f.expectEnd(peer, node.ErrOffline)
			a.Close()
			b.Close()
			if _, err := f.raw(id, tok, node.Request{Op: node.OpCaption}); !errors.Is(err, stream.ErrRevoked) {
				t.Fatalf("reconnect: %v", err)
			}
			f.drained()
		})
	}
}

func TestOnlyNamedEndpoints(t *testing.T) {
	f := setup(t)
	req := node.Request{Op: node.OpCaption}
	send, recv := f.issue(f.route, f.a), f.issue(f.route, f.b)
	deny := func(id *stream.Identity, tok *stream.Token, r node.Request, want error) {
		t.Helper()
		if _, err := f.raw(id, tok, r); !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
	}
	deny(f.a, send, req, node.ErrOffline)
	deny(f.c, recv, req, stream.ErrHolder)
	deny(f.a, send, node.Request{Op: node.OpTalk}, stream.ErrForbidden)
	deny(f.b, recv, node.Request{Op: node.OpCaption, Target: f.c.ID()}, node.ErrBadRequest)
	deny(f.b, recv, node.Request{Op: node.OpCaption, Params: []byte("{}")}, node.ErrBadRequest)
	b := f.open(f.b, recv)
	deny(f.b, recv, req, node.ErrDenied)
	r := f.route
	r.Session = "game-2"
	deny(f.a, f.issue(r, f.a), req, node.ErrOffline)
	r = f.route
	r.Language = "ja"
	deny(f.a, f.issue(r, f.a), req, node.ErrOffline)
	a := f.open(f.a, send)
	deny(f.a, send, req, node.ErrDenied)
	a.Close()
	f.expectEnd(b, node.ErrOffline)
	b.Close()
	f.drained()
}

func TestInvalidPayload(t *testing.T) {
	target := func(s string) contract.Frame {
		return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: []byte(s)}
	}
	for name, bad := range map[string]contract.Frame{
		"audio":      {Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{0, 0}},
		"text":       contract.Text("hi"),
		"control":    contract.Control("update", nil),
		"raw":        target(`{"role":"source","id":"1","text":"原文"}`),
		"missing-id": target(`{"role":"target","text":"hi"}`),
		"unknown":    target(`{"role":"target","id":"1","extra":1}`),
		"trailing":   target(`{"role":"target","id":"1"}{}`),
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			b := f.open(f.b, f.issue(f.route, f.b))
			// 绕开本地编解码检查，验证中继也会独立拒绝。
			call, err := f.raw(f.a, f.issue(f.route, f.a), node.Request{Op: node.OpCaption})
			if err != nil {
				t.Fatal(err)
			}
			a := call.Talk()
			if err := a.SendFrame(f.ctx, bad); err != nil {
				t.Fatal(err)
			}
			if m, err := a.Recv(f.ctx); err != nil || !m.Done || !errors.Is(m.Err, node.ErrBadRequest) {
				t.Fatalf("got %+v %v", m, err)
			}
			f.expectEnd(b, node.ErrOffline)
		})
	}
}

func TestCredentialLimits(t *testing.T) {
	f := setup(t)
	owner := f.srv.Identity
	for _, tc := range []struct {
		name  string
		right stream.Rights
		scope []string
		kind  contract.Kind
		seal  bool
	}{
		{"talk", stream.RightTalk, nil, contract.KindText, true},
		{"signal", stream.RightSignal, nil, contract.KindText, true},
		{"no scope", stream.RightCaption, nil, contract.KindText, true},
		{"unsealed", stream.RightCaption, []string{"game-1/en/" + f.a.ID() + "/" + f.b.ID()}, contract.KindText, false},
		{"wrong kind", stream.RightCaption, []string{"game-1/en/" + f.a.ID() + "/" + f.b.ID()}, contract.KindAudio, true},
	} {
		tok, err := stream.Issue(owner, stream.NodeAddr(owner.PublicKey()), stream.Caveats{
			Holder: f.b.PublicKey(), Rights: tc.right, Scope: tc.scope, Kinds: []contract.Kind{tc.kind}, NotAfter: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		if tc.seal {
			tok, err = tok.Seal()
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err = f.raw(f.b, tok, node.Request{Op: node.OpCaption}); !errors.Is(err, stream.ErrForbidden) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestExpiryStopsIdleLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		b, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		route := captiongw.Route{Session: "game", Language: "en", From: server.ID(), To: b.ID()}
		tok, err := route.Issue(server, b.ID(), time.Now().Add(10*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		s := nodegw.Server{Identity: server, Caption: new(captiongw.Server).Serve}
		dial := func() (*captiongw.Link, error) {
			up, down := stream.Pipe()
			go s.Serve(t.Context(), down)
			return captiongw.Open(t.Context(), up, node.DialOptions{Identity: b, Token: tok.String()})
		}
		l, err := dial()
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		time.Sleep(10 * time.Second)
		if _, err = l.Recv(t.Context()); !errors.Is(err, stream.ErrExpired) {
			t.Fatalf("active: %v", err)
		}
		if _, err = dial(); !errors.Is(err, stream.ErrExpired) {
			t.Fatalf("reconnect: %v", err)
		}
	})
}
