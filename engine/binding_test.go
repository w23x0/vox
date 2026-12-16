package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

func checkInvalidBinding(t *testing.T, b ProfileBinding) {
	t.Helper()
	if b.Valid() {
		t.Fatal("invalid binding still valid")
	}
	if s, err := b.Open(t.Context(), OpenOptions{Profile: "m", Mode: contract.Unary}); s != nil || !errors.Is(err, ErrUnknownProfile) {
		t.Fatal("invalid binding accepted by Open")
	}
	tok, err := b.IssueToken(t.Context(), contract.TokenOptions{})
	if !errors.Is(err, ErrUnknownProfile) || tok.Driver != "" || tok.Config != nil || !tok.ExpiresAt.IsZero() {
		t.Fatal("invalid binding not rejected with an empty token")
	}
}

func TestProfileBindingLifecycle(t *testing.T) {
	var zero ProfileBinding
	checkInvalidBinding(t, zero)
	if zero.Info() != (ProfileInfo{}) || zero.Generation() != 0 {
		t.Fatal("non-empty zero binding")
	}
	p := Profile{Driver: "echo", Hidden: true, Config: json.RawMessage(`{"asr":true,"private":"test-marker"}`)}
	profiles := map[string]Profile{
		"m": p, "other": p,
		"route": {Route: &RouteConfig{Candidates: []string{"m"}}},
	}
	ten := openTenant(t, nil, profiles)
	defer ten.Close()
	for _, name := range []string{"missing", "route"} {
		if b, ok := ten.BindProfile(name); ok || b != zero {
			t.Errorf("bound %q", name)
		}
	}
	b, ok := ten.BindProfile("m")
	if !ok || !b.Valid() || b.Generation() != 1 {
		t.Fatal("could not bind hidden model")
	}
	other, _ := ten.BindProfile("other")
	again, _ := ten.BindProfile("m")
	if b != again || b == other || other.Generation() != b.Generation() {
		t.Fatal("binding identity within one snapshot")
	}
	info := b.Info()
	if info.Name != "m" || info.Driver != "echo" || info.Route != nil || info.Spec == nil || info.Spec.AudioIn == nil {
		t.Fatal("incorrect binding info")
	}
	info.Spec.AudioIn.Rate = 1
	if b.Info().Spec.AudioIn.Rate != 16000 {
		t.Fatal("Info returned shared spec")
	}
	raw, err := json.Marshal(b)
	if err != nil || string(raw) != "{}" || strings.Contains(fmt.Sprintf("%v %+v %#v", b, b, b), "test-marker") {
		t.Fatal("binding exposes private fields")
	}
	if err := ten.Replace(map[string]Profile{"m": {Driver: "missing-driver"}}); err == nil || !b.Valid() {
		t.Fatal("failed replacement invalidated binding")
	}
	// 相同字节也会重新打开 driver。旧版本号不能随租户改变。
	if err := ten.Replace(profiles); err != nil {
		t.Fatal(err)
	}
	fresh, _ := ten.BindProfile("m")
	if !fresh.Valid() || fresh == b || b.Generation() != 1 || fresh.Generation() != 2 {
		t.Fatal("replacement did not publish a new generation")
	}
	checkInvalidBinding(t, b)
	if err := ten.Replace(map[string]Profile{"m": echoProfile("p/new")}); err != nil {
		t.Fatal(err)
	}
	checkInvalidBinding(t, fresh)
	if fresh.Info().Spec.Transcribe == nil {
		t.Fatal("stale binding describes the new model")
	}
	current, _ := ten.BindProfile("m")
	ten.Close()
	checkInvalidBinding(t, current)
	if _, ok := ten.BindProfile("m"); ok {
		t.Fatal("bound closed tenant")
	}
}

func TestProfileBindingOpen(t *testing.T) {
	rec := new(recorder)
	ten, err := New(rec).AddTenant(TenantConfig{ID: "t", MaxSessions: 1, Profiles: map[string]Profile{
		"m": echoProfile("p/m"), "other": echoProfile("p/m"),
		"route": {Route: &RouteConfig{Candidates: []string{"m"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	b, _ := ten.BindProfile("m")
	for _, name := range []string{"", "other", "route"} {
		if _, err := b.Open(t.Context(), OpenOptions{Profile: name, Mode: contract.Unary}); !errors.Is(err, ErrUnknownProfile) {
			t.Fatalf("accepted mismatched profile %q", name)
		}
	}
	if _, err := b.Open(t.Context(), OpenOptions{Profile: "m", Mode: 99}); err == nil {
		t.Fatal("invalid mode accepted")
	}
	if _, err := b.Open(t.Context(), OpenOptions{Profile: "m", Mode: contract.Unary, Thread: "x"}); !errors.Is(err, contract.ErrThreadNotFound) {
		t.Fatal("unknown thread accepted")
	}
	o := OpenOptions{Profile: "m", Mode: contract.Unary, Caller: "tester"}
	s, err := b.Open(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel()
	if got, ok := ten.Session(s.ID()); !ok || got != s {
		t.Fatal("bound session was not registered")
	}
	if _, err := ten.Open(t.Context(), o); !errors.Is(err, ErrTooManySessions) {
		t.Fatal("bound session did not consume a slot")
	}
	if _, err := b.Open(t.Context(), o); !errors.Is(err, ErrTooManySessions) {
		t.Fatal("bound Open bypassed session limit")
	}
	s.Start()
	if err := s.Send(t.Context(), contract.Text("hi")); err != nil {
		t.Fatal(err)
	}
	s.CloseInput()
	<-s.Done()
	info, _, err := rec.only(t)
	if err != nil || info.ID != s.ID() || info.Profile != "m" || info.Via != "" || info.Caller != o.Caller || info.Upstream != "p/m" {
		t.Fatal("bound session did not use normal hooks")
	}
	if got := candidateStats(t, ten, "m"); got.Samples != 1 {
		t.Fatalf("bound session samples = %d", got.Samples)
	}
}

// 测试 driver 在读能力或签发途中交还控制权，允许测试精确安排重载或关停。
type testIssuerDriver struct{}

type testIssuer struct {
	hopModel
	onSpec  func()
	onIssue func()
}

func (testIssuerDriver) Open(json.RawMessage) (contract.Model, error) { return &testIssuer{}, nil }

func (m *testIssuer) Spec() contract.Spec {
	if m.onSpec != nil {
		m.onSpec()
	}
	return m.hopModel.Spec()
}

func (m *testIssuer) IssueToken(_ context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	if m.onIssue != nil {
		m.onIssue()
	}
	return contract.ShortToken{Config: json.RawMessage(`{}`), ExpiresAt: time.Now().Add(o.TTL)}, nil
}

func init() { contract.Register("engine-test-issuer", testIssuerDriver{}) }

func TestProfileBindingReloadBeforeRegister(t *testing.T) {
	ten := openTenant(t, nil, map[string]Profile{"m": {Driver: "engine-test-issuer"}})
	defer ten.Close()
	b, _ := ten.BindProfile("m")
	ten.profiles().models["m"].model.(*testIssuer).onSpec = func() {
		if err := ten.Replace(map[string]Profile{"m": echoProfile("p/new")}); err != nil {
			t.Fatal(err)
		}
	}
	s, err := b.Open(t.Context(), OpenOptions{Profile: "m", Mode: contract.Unary})
	if s != nil || !errors.Is(err, ErrUnknownProfile) || len(ten.Sessions()) != 0 {
		t.Fatal("registered stale binding during reload")
	}
}

func TestProfileBindingIssueToken(t *testing.T) {
	ten := tokenTenant(t)
	b, _ := ten.BindProfile("live")
	tok, err := b.IssueToken(t.Context(), contract.TokenOptions{TTL: time.Minute})
	if err != nil || tok.Driver != "echo" || len(tok.Config) == 0 {
		t.Fatal("failed to issue bound token")
	}
	m, err := contract.OpenToken(tok)
	if err != nil || m.(contract.Describer).Spec().Upstream != b.Info().Spec.Upstream {
		t.Fatal("token does not open bound model")
	}
	other, _ := ten.BindProfile("other")
	if _, err := other.IssueToken(t.Context(), contract.TokenOptions{}); !errors.Is(err, contract.ErrNoToken) {
		t.Fatal("non-issuer accepted")
	}
}

func TestProfileBindingRejectsTokenAfterReloadOrClose(t *testing.T) {
	for _, action := range []string{"replace", "close"} {
		t.Run(action, func(t *testing.T) {
			p := Profile{Driver: "engine-test-issuer"}
			ten := openTenant(t, nil, map[string]Profile{"m": p})
			defer ten.Close()
			b, _ := ten.BindProfile("m")
			issuer := ten.profiles().models["m"].model.(*testIssuer)
			issuer.onIssue = func() {
				if action == "close" {
					ten.Close()
					return
				}
				p.Config = json.RawMessage(`{}`)
				if err := ten.Replace(map[string]Profile{"m": p}); err != nil {
					t.Fatal(err)
				}
				ten.profiles().models["m"].model.(*testIssuer).onIssue = func() {
					t.Fatal("old binding called new issuer")
				}
			}
			tok, err := b.IssueToken(t.Context(), contract.TokenOptions{})
			if !errors.Is(err, ErrUnknownProfile) || tok.Driver != "" || tok.Config != nil || !tok.ExpiresAt.IsZero() {
				t.Fatal("returned a token after the issuer changed")
			}
			checkInvalidBinding(t, b)
		})
	}
}

func TestProfileBindingConcurrentReplace(t *testing.T) {
	ten := openTenant(t, nil, map[string]Profile{"m": echoProfile("p/initial")})
	defer ten.Close()
	const writers, rounds = 3, 50
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range writers {
		wg.Go(func() {
			<-start
			for j := range rounds {
				if err := ten.Replace(map[string]Profile{"m": echoProfile(fmt.Sprintf("p/%d-%d", i, j))}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 3 {
		wg.Go(func() {
			<-start
			for range rounds {
				b, ok := ten.BindProfile("m")
				if !ok {
					t.Error("missing model during replacement")
					return
				}
				s, err := b.Open(t.Context(), OpenOptions{Profile: "m", Mode: contract.Unary})
				if errors.Is(err, ErrUnknownProfile) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if s.Info().Upstream != b.Info().Spec.Upstream {
					t.Error("opened a different instance")
				}
				s.Cancel()
				<-s.Done()
			}
		})
	}
	close(start)
	wg.Wait()
	final, _ := ten.BindProfile("m")
	if final.Generation() != 1+writers*rounds {
		t.Fatalf("lost concurrent replacement, generation %d", final.Generation())
	}
}
