package captiongw_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 收到首帧就发预览。hold 模拟厂商还在等定稿，检查中途断线是否真能取消上游。
type testModel string

func init()                                                        { contract.Register("captiongw-test", testModel("")) }
func (testModel) Open(raw json.RawMessage) (contract.Model, error) { return testModel(raw), nil }
func (testModel) Spec() contract.Spec {
	return contract.Spec{Upstream: "test/live", AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}, LiveTranslate: &contract.LiveTranslate{AutoSource: true, TextOnly: true, Targets: []string{"en"}}, Modes: []contract.Mode{contract.Duplex}}
}
func (m testModel) Run(ctx context.Context, c contract.Call) error {
	emit := func(final bool) error {
		b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: "one", Text: "Hi", Final: final})
		return c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
	}
	var n int64
	if m == `"metered"` {
		// 模拟取消或超额后，厂商才给出最终账单。
		defer func() { c.Report(contract.Usage{InputTokens: n, Requests: 1}) }()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-c.In:
			if !ok {
				switch m {
				case `"hold"`:
					<-ctx.Done()
					return ctx.Err()
				case `"reject"`:
					return &contract.UpstreamError{Class: contract.UpstreamPermission, Message: "fake-vendor-body", Code: "fake-secret"}
				}
				if m != `"metered"` {
					c.Report(contract.Usage{InputTokens: n})
				}
				return emit(true)
			}
			n++
			if n == 1 {
				if err := emit(false); err != nil {
					return err
				}
			}
		}
	}
}

func fakeTenant(t *testing.T, mode string) *engine.Tenant {
	cfg, _ := json.Marshal(mode)
	return testTenant(t, map[string]engine.Profile{"live": {Driver: "captiongw-test", Config: cfg}})
}

func TestStopTranslation(t *testing.T) {
	for _, why := range []string{"sender-left", "receiver-left", "sender-revoked", "receiver-revoked", "limit", "timeout", "reject"} {
		t.Run(why, func(t *testing.T) {
			f := setup(t)
			mode := "hold"
			if why == "reject" {
				mode = "reject"
			}
			ten := fakeTenant(t, mode)
			p := servicePolicy()
			if why == "timeout" {
				p.MaxSessionSeconds = 1
			}
			p.MaxConcurrent = 1
			usages := f.translator(ten, p, false)
			o, opt := f.translation(routing.Service)
			recv := f.issue(f.route, f.b)
			b := f.open(f.b, recv)
			a := f.start(o, opt)
			if err := a.Send(f.ctx, make([]byte, 32000)); err != nil {
				t.Fatal(err)
			}
			if c, err := b.Recv(f.ctx); err != nil || c.Final {
				t.Fatalf("preview %v %v", c, err)
			}
			if len(ten.Sessions()) != 1 {
				t.Fatal("model did not start")
			}
			second, opts := f.translation(routing.Service)
			if _, err := captiongw.OpenTranslation(f.ctx, f.dial(), second, opts); !errors.Is(err, node.ErrLimit) {
				t.Fatalf("concurrency %v", err)
			}
			if why != "limit" {
				if err := a.End(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			var wantA, wantB error = node.ErrOffline, node.ErrOffline
			switch why {
			case "sender-left":
				a.Close()
			case "receiver-left":
				b.Close()
			case "sender-revoked", "receiver-revoked":
				tok := recv
				if why == "sender-revoked" {
					tok, _ = stream.ParseToken(o.Token)
					wantA = stream.ErrRevoked
				} else {
					wantB = stream.ErrRevoked
				}
				f.rev.Revoke(tok.IDs()[0], tok.NotAfter())
				if n := f.srv.Recheck(); n != 1 {
					t.Fatalf("cut %d", n)
				}
			case "limit":
				if err := a.Send(f.ctx, []byte{0, 1}); err != nil {
					t.Fatal(err)
				}
				wantA = node.ErrLimit
			case "timeout":
				wantA = node.ErrLimit
			}
			if why != "sender-left" {
				_, err := a.Wait(f.ctx)
				if why == "reject" {
					var ue *contract.UpstreamError
					if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission || strings.Contains(err.Error(), "fake-") || ue.Code != "" {
						t.Fatalf("upstream error %+v", err)
					}
				} else if !errors.Is(err, wantA) {
					t.Fatalf("A got %v want %v", err, wantA)
				}
			}
			if why != "receiver-left" {
				f.expectEnd(b, wantB)
			}
			b.Close()
			a.Close()
			f.drained()
			if len(ten.Sessions()) != 0 {
				t.Fatal("upstream still running")
			}
			select {
			case u := <-usages:
				if u.AudioSeconds != 1 || u.Payment != routing.Service {
					t.Fatal(u)
				}
			default:
				t.Fatal("missing usage")
			}
			if len(usages) != 0 {
				t.Fatal("duplicate invocation")
			}
			// 换一份获准的调用可重新占用释放的名额。
			next := f.open(f.b, f.issue(f.route, f.b))
			retry := f.start(second, opts)
			retry.Close()
			f.expectEnd(next, node.ErrOffline)
			next.Close()
			f.drained()
		})
	}
}

func TestReliableAudioAndCumulativeLimit(t *testing.T) {
	f := setup(t)
	p := servicePolicy()
	p.MaxCalls = 5
	ten := fakeTenant(t, "ok")
	usage := f.translator(ten, p, false)
	o, opt := f.translation(routing.Service)
	for i := 0; i < 2; i++ {
		b := f.open(f.b, f.issue(f.route, f.b))
		a := f.start(o, opt)
		for range 200 {
			if err := a.Send(f.ctx, make([]byte, 80)); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.End(f.ctx); err != nil {
			t.Fatal(err)
		}
		for _, final := range []bool{false, true} {
			if c, err := b.Recv(f.ctx); err != nil || c.Final != final {
				t.Fatalf("caption %v %v", c, err)
			}
		}
		f.expectEnd(b, io.EOF)
		got, err := a.Wait(f.ctx)
		if err != nil || got == nil || got.InputTokens != 200 {
			t.Fatalf("usage %v, err %v", got, err)
		}
		if u := <-usage; u.AudioSeconds != 0.5 || u.Usage != *got {
			t.Fatal(u)
		}
		a.Close()
		b.Close()
		f.drained()
	}
	if _, err := captiongw.OpenTranslation(f.ctx, f.dial(), o, opt); !errors.Is(err, node.ErrLimit) {
		t.Fatal(err)
	}
}

func TestLimitedGrantsOnly(t *testing.T) {
	f := setup(t)
	target, _, calls, grants := geminiVendor(t, f)
	ten := fakeTenant(t, "ok")
	s := new(captiongw.Server)
	for _, change := range []func(*captiongw.TranslationPolicy){
		func(p *captiongw.TranslationPolicy) { p.MaxCalls = 0 },
		func(p *captiongw.TranslationPolicy) { p.MaxSessionSeconds = -1 },
		func(p *captiongw.TranslationPolicy) { p.MaxConcurrent = 0 },
		func(p *captiongw.TranslationPolicy) { p.MaxAudioSeconds = 0 },
		func(p *captiongw.TranslationPolicy) { p.Service = []string{"unknown"} },
		func(p *captiongw.TranslationPolicy) { p.Service = nil },
		func(p *captiongw.TranslationPolicy) {
			x := target
			x.Driver = "dashscope"
			p.Delegated = map[string]contract.TranslationTarget{"live": x}
		},
		func(p *captiongw.TranslationPolicy) {
			x := target
			x.Model = "gemini-4-live"
			p.Delegated = map[string]contract.TranslationTarget{"live": x}
		},
	} {
		p := servicePolicy()
		change(&p)
		if _, err := captiongw.NewTranslator(s, ten, p, nil); err == nil {
			t.Fatal("accepted invalid policy")
		}
	}
	p := servicePolicy()
	p.Delegated = map[string]contract.TranslationTarget{"live": target}
	usage := f.translator(ten, p, false)
	for _, grant := range []map[string]any{
		{"token": "long-key", "expires_at": time.Now().Add(time.Minute)},
		{"token": "auth_tokens/x", "expires_at": time.Now().Add(-time.Minute)},
		{"token": "auth_tokens/x", "expires_at": time.Now().Add(time.Hour)},
		{"token": "auth_tokens/x", "expires_at": time.Now().Add(time.Minute), "endpoint": target.Endpoint},
		{"token": "auth_tokens/x", "expires_at": time.Now().Add(time.Minute), "api_key_env": "key"},
	} {
		b := f.open(f.b, f.issue(f.route, f.b))
		o, _ := f.translation(routing.Delegated)
		tok, _ := stream.ParseToken(o.Token)
		call, err := f.raw(f.a, tok, node.Request{Op: node.OpTranslate})
		if err != nil {
			t.Fatal(err)
		}
		tc := call.Talk()
		if err = tc.SendJSON(f.ctx, grant); err != nil {
			t.Fatal(err)
		}
		m, err := tc.Recv(f.ctx)
		if err != nil || !errors.Is(m.Err, stream.ErrForbidden) {
			t.Fatalf("grant result %+v %v", m, err)
		}
		f.expectEnd(b, node.ErrOffline)
		tc.Close()
		b.Close()
		f.drained()
	}
	if len(usage) > 0 || len(ten.Sessions()) != 0 || calls.Load() != 0 || grants.Load() != 0 {
		t.Fatal("should never call or switch payer")
	}
}
