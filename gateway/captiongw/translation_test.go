package captiongw_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/gemini"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func servicePolicy() captiongw.TranslationPolicy {
	return captiongw.TranslationPolicy{Service: []string{"live"}, MaxConcurrent: 2, MaxSessionSeconds: 30, MaxCalls: 1, MaxAudioSeconds: 1}
}
func (f *fixture) translator(ten *engine.Tenant, p captiongw.TranslationPolicy, relay bool) <-chan captiongw.TranslationUsage {
	f.t.Helper()
	us := make(chan captiongw.TranslationUsage, 16)
	server := new(captiongw.Server)
	translator, err := captiongw.NewTranslator(server, ten, p, func(u captiongw.TranslationUsage) { us <- u })
	if err != nil {
		f.t.Fatal(err)
	}
	f.srv.Translate = translator.Serve
	f.srv.Caption = server.Receive
	if relay {
		f.srv.Caption = server.Serve
	}
	return us
}
func (f *fixture) translation(payment routing.Payment) (node.DialOptions, captiongw.TranslationOptions) {
	f.t.Helper()
	tr := captiongw.Translation{Route: f.route, Profile: "live", Payment: payment}
	tok, err := tr.Issue(f.srv.Identity, time.Now().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return node.DialOptions{Identity: f.a, Token: tok.String()}, captiongw.TranslationOptions{AllowVoice: true, Expected: tr}
}
func (f *fixture) start(o node.DialOptions, opt captiongw.TranslationOptions) *captiongw.TranslationLink {
	f.t.Helper()
	a, err := captiongw.OpenTranslation(f.ctx, f.dial(), o, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { a.Close() })
	return a
}

func TestServiceTranslation(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	usage := f.translator(ten, servicePolicy(), true)
	o, opt := f.translation(routing.Service)
	b := f.open(f.b, f.issue(f.route, f.b))
	a := f.start(o, opt)
	if a.AudioIn().Rate != 16000 {
		t.Fatal(a.AudioIn())
	}
	if _, err := f.raw(f.a, f.issue(f.route, f.a), node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("duplicate sender: %v", err)
	}
	if err := a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if err := a.End(f.ctx); err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{"See", "See you."} {
		got, err := b.Recv(f.ctx)
		want := contract.Caption{Role: contract.CaptionTarget, ID: "t1", Ref: "s1", Text: text, Final: i == 1}
		if err != nil || got != want {
			t.Fatalf("got %+v %v", got, err)
		}
	}
	f.expectEnd(b, io.EOF)
	if _, err := a.Wait(f.ctx); err != nil {
		t.Fatal(err)
	}
	u := <-usage
	if calls.Load() != 1 || u.Payment != routing.Service || u.Profile != "live" || u.AudioSeconds != 2.0/16000 || u.UsageReported {
		t.Fatal(calls.Load(), u)
	}
	a.Close()
	b.Close()
	f.drained()
	if _, err := captiongw.OpenTranslation(f.ctx, f.dial(), o, opt); !errors.Is(err, node.ErrLimit) {
		t.Fatalf("reconnect %v", err)
	}
	if len(ten.Sessions()) != 0 {
		t.Fatal("session leaked")
	}
}

func TestTranslationBoundaries(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	f.translator(ten, servicePolicy(), false)
	o, opt := f.translation(routing.Service)
	tok, _ := stream.ParseToken(o.Token)
	if _, err := f.raw(f.a, tok, node.Request{Op: node.OpTranslate}); !errors.Is(err, node.ErrOffline) {
		t.Fatal(err)
	}
	b := f.open(f.b, f.issue(f.route, f.b))
	defer b.Close()
	deny := func(id *stream.Identity, token *stream.Token, req node.Request, want error) {
		t.Helper()
		if _, err := f.raw(id, token, req); !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
	}
	deny(f.c, tok, node.Request{Op: node.OpTranslate}, stream.ErrHolder)
	deny(f.a, tok, node.Request{Op: node.OpCaption}, stream.ErrForbidden)
	deny(f.a, tok, node.Request{Op: node.OpTranslate, Params: []byte(`{}`)}, node.ErrBadRequest)
	deny(f.a, f.issue(f.route, f.a), node.Request{Op: node.OpTranslate}, stream.ErrForbidden)
	deny(f.a, f.issue(f.route, f.a), node.Request{Op: node.OpCaption}, node.ErrDenied)
	denied, _ := f.translation(routing.Delegated)
	dtok, _ := stream.ParseToken(denied.Token)
	deny(f.a, dtok, node.Request{Op: node.OpTranslate}, node.ErrNoRoute)
	unlisted := opt.Expected
	unlisted.Profile = "other"
	utok, _ := unlisted.Issue(f.srv.Identity, time.Now().Add(time.Minute))
	deny(f.a, utok, node.Request{Op: node.OpTranslate}, node.ErrNoRoute)
	for _, change := range []func(*captiongw.TranslationOptions){
		func(c *captiongw.TranslationOptions) { c.AllowVoice = false },
		func(c *captiongw.TranslationOptions) { c.Expected.Payment = routing.Delegated },
		func(c *captiongw.TranslationOptions) { c.Expected.To = f.c.ID() },
		func(c *captiongw.TranslationOptions) { c.Tenant = ten },
	} {
		bad := opt
		change(&bad)
		if _, err := captiongw.OpenTranslation(f.ctx, f.dial(), o, bad); !errors.Is(err, stream.ErrForbidden) {
			t.Fatal(err)
		}
	}
	call, err := f.raw(f.a, tok, node.Request{Op: node.OpTranslate})
	if err != nil {
		t.Fatal(err)
	}
	tc := call.Talk()
	if err := tc.SendFrame(f.ctx, contract.Text("not audio")); err != nil {
		t.Fatal(err)
	}
	m, err := tc.Recv(f.ctx)
	if err != nil || !errors.Is(m.Err, node.ErrBadRequest) {
		t.Fatalf("%+v %v", m, err)
	}
	f.expectEnd(b, node.ErrOffline)
	if calls.Load() != 0 {
		t.Fatalf("unauthorized calls %d", calls.Load())
	}
}

func testTenant(t *testing.T, profiles map[string]engine.Profile) *engine.Tenant {
	t.Helper()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "test", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

func geminiVendor(t *testing.T, f *fixture) (contract.TranslationTarget, *engine.Tenant, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var calls, grants atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/auth_tokens" {
			grants.Add(1)
			var req struct {
				Uses                     int
				FieldMask                string
				BidiGenerateContentSetup struct{ Model string }
			}
			if r.Method != "POST" || r.Header.Get("X-Goog-Api-Key") != "fake-private" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Uses != 1 || req.FieldMask != "model" || req.BidiGenerateContentSetup.Model != "models/gemini-4-live-translate" {
				t.Error("incorrect token request")
			}
			fmt.Fprint(w, `{"name":"auth_tokens/short","uses":1}`)
			return
		}
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, ".BidiGenerateContentConstrained") || r.Header.Get("Authorization") != "Token auth_tokens/short" || r.Header.Get("X-Goog-Api-Key") != "" {
			t.Error("wrong credential or endpoint")
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		read := func(want string) bool {
			_, b, err := ws.Read(f.ctx)
			if err != nil || !bytes.Contains(b, []byte(want)) {
				t.Errorf("expected %s, got %s %v", want, b, err)
				return false
			}
			return true
		}
		if !read("models/gemini-4-live-translate") {
			return
		}
		if err := wsjson.Write(f.ctx, ws, map[string]any{"setupComplete": map[string]any{}}); err != nil {
			t.Error(err)
			return
		}
		if !read("AQIDBA==") || !read("audioStreamEnd") {
			return
		}
		for _, m := range []string{
			`{"serverContent":{"inputTranscription":{"text":"hidden"},"outputTranscription":{"text":"Hi"}}}`,
			`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":7,"responseTokenCount":2}}`,
		} {
			if err := ws.Write(f.ctx, websocket.MessageText, []byte(m)); err != nil {
				t.Error(err)
				return
			}
		}
		_, _, _ = ws.Read(f.ctx)
	}))
	t.Cleanup(upstream.Close)
	target := contract.TranslationTarget{Driver: "gemini", Model: "gemini-4-live-translate", APIVersion: "v1beta", Endpoint: upstream.URL}
	cfg, _ := json.Marshal(map[string]string{"model": target.Model, "endpoint": upstream.URL, "api_key": "fake-private"})
	return target, testTenant(t, map[string]engine.Profile{"mine": {Driver: "gemini", Config: cfg}}), &calls, &grants
}

type observeWire struct {
	stream.Conn
	t      *testing.T
	grants int
}

func (c *observeWire) Send(ctx context.Context, b []byte) error {
	for _, s := range []string{"fake-private", "api_key", "endpoint", "api_version"} {
		if bytes.Contains(b, []byte(s)) {
			c.t.Errorf("unexpected %s on wire", s)
		}
	}
	if bytes.Contains(b, []byte("auth_tokens/short")) {
		c.grants++
	}
	return c.Conn.Send(ctx, b)
}

func TestRestrictedUserGrant(t *testing.T) {
	f := setup(t)
	target, owner, calls, grants := geminiVendor(t, f)
	p := servicePolicy()
	p.Service = nil
	p.Delegated = map[string]contract.TranslationTarget{"live": target}
	usage := f.translator(testTenant(t, nil), p, false)
	b := f.open(f.b, f.issue(f.route, f.b))
	o, opt := f.translation(routing.Delegated)
	opt.Tenant = owner
	opt.Profile = "mine"
	wire := &observeWire{Conn: f.dial(), t: t}
	a, err := captiongw.OpenTranslation(f.ctx, wire, o, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err = a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if err = a.End(f.ctx); err != nil {
		t.Fatal(err)
	}
	var first contract.Caption
	for i := 0; i < 2; i++ {
		c, err := b.Recv(f.ctx)
		if err != nil || c.Role != contract.CaptionTarget || c.Text != "Hi" || c.Final != (i == 1) || c.ID == "" || (i == 1 && c.ID != first.ID) {
			t.Fatalf("B got %+v %v", c, err)
		}
		first = c
	}
	f.expectEnd(b, io.EOF)
	reported, err := a.Wait(f.ctx)
	if err != nil || reported == nil || reported.InputTokens != 7 || reported.OutputTokens != 2 {
		t.Fatalf("usage %+v err %v", reported, err)
	}
	u := <-usage
	if !u.UsageReported || u.Usage != *reported || u.Payment != routing.Delegated || calls.Load() != 1 || grants.Load() != 1 || wire.grants != 1 {
		t.Fatal(u, calls.Load(), grants.Load(), wire.grants)
	}
}

func TestVendorDeniesGrantNeverChargesService(t *testing.T) {
	f := setup(t)
	ten, serviceCalls := dashTranslation(t, f)
	var grants, userCalls atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/auth_tokens" {
			grants.Add(1)
			fmt.Fprint(w, `{"name":"auth_tokens/private-test","uses":1}`)
			return
		}
		userCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":403,"message":"auth_tokens/private-test private-body","status":"PERMISSION_DENIED"}}`)
	}))
	defer vendor.Close()
	target := contract.TranslationTarget{Driver: "gemini", Model: "gemini-4-live-translate", APIVersion: "v1beta", Endpoint: vendor.URL}
	cfg, _ := json.Marshal(map[string]string{"model": target.Model, "endpoint": vendor.URL, "api_key": "fake-private"})
	owner := testTenant(t, map[string]engine.Profile{"mine": {Driver: "gemini", Config: cfg}})
	p := servicePolicy()
	p.Delegated = map[string]contract.TranslationTarget{"live": target}
	usage := f.translator(ten, p, false)
	b := f.open(f.b, f.issue(f.route, f.b))
	defer b.Close()
	o, opt := f.translation(routing.Delegated)
	opt.Tenant = owner
	opt.Profile = "mine"
	a := f.start(o, opt)
	if err := a.Send(f.ctx, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	_ = a.End(f.ctx)
	_, err := a.Wait(f.ctx)
	if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "auth_tokens/") {
		t.Fatalf("unexpected result %v", err)
	}
	f.expectEnd(b, node.ErrOffline)
	if u := <-usage; u.Payment != routing.Delegated || grants.Load() != 1 || userCalls.Load() != 1 || serviceCalls.Load() != 0 {
		t.Fatal("repeated or changed payer", u)
	}
}
