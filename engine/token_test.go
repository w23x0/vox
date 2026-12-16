package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

func tokenTenant(t *testing.T) *Tenant {
	t.Helper()
	e := New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"live":   {Driver: "echo", Config: json.RawMessage(`{"upstream":"p/live","ready":true,"delay_ms":30}`)},
		"other":  {Driver: "engine-test-hop", Config: json.RawMessage(`{"node":"friend"}`)},
		"peer/x": hopProfile(`{}`),
		"route":  {Route: &RouteConfig{Candidates: []string{"live", "peer/x"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

func TestIssueToken(t *testing.T) {
	ten := tokenTenant(t)
	tok, err := ten.IssueToken(context.Background(), "live", contract.TokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Driver != "echo" || len(tok.Config) == 0 || time.Until(tok.ExpiresAt) <= 0 {
		t.Fatal("incomplete or expired token")
	}
	if !ten.CanIssueToken("live") || ten.CanIssueToken("route") || ten.CanIssueToken("other") || ten.CanIssueToken("nope") {
		t.Fatal("CanIssueToken")
	}
	if _, err := ten.IssueToken(context.Background(), "route", contract.TokenOptions{}); !errors.Is(err, contract.ErrNoToken) {
		t.Fatalf("route: %v", err)
	}
	if _, err := ten.IssueToken(context.Background(), "other", contract.TokenOptions{}); !errors.Is(err, contract.ErrNoToken) {
		t.Fatalf("hop model on another machine: %v", err)
	}
	m, err := contract.OpenToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	if s := m.(contract.Describer).Spec(); s.Upstream != "p/live" {
		t.Fatalf("opened spec %+v", s)
	}
}

// 临时模型开会话：照样走钩子和延迟统计；本机直连的按上游模型记一份，不进按 profile 名的选路统计。
func TestOpenModelRecordsUpstreamLatency(t *testing.T) {
	ten := tokenTenant(t)
	tok, _ := ten.IssueToken(context.Background(), "live", contract.TokenOptions{})
	m, err := contract.OpenToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	if ten.UpstreamLatency("p/live").Samples != 0 {
		t.Fatal("no samples yet")
	}
	s, err := ten.OpenModel(context.Background(), AdHocModel{Name: "peer/x", Driver: "echo", Model: m}, OpenOptions{Mode: contract.Duplex, Caller: "x"})
	if err != nil {
		t.Fatal(err)
	}
	info := s.Info()
	if info.Profile != "peer/x" || info.Driver != "echo" || info.Upstream != "p/live" || info.Caller != "x" {
		t.Fatalf("info %+v", info)
	}
	sub := s.Subscribe(queue.Reliable, 8)
	s.Start()
	if f := <-sub.C(); !f.IsControl(contract.CtlReady) {
		t.Fatalf("first frame %v", f)
	}
	s.Cancel()
	<-s.Done()
	if st := ten.UpstreamLatency("p/live"); st.Samples != 1 || st.Latency <= 0 {
		t.Fatalf("upstream stats %+v", st)
	}
	if st := candidateStats(t, ten, "peer/x"); st.Samples != 0 {
		t.Fatalf("ad-hoc session went into route stats: %+v", st)
	}
	// 仅探测握手，未产生内容，不能给候选记一次首字延迟。
	s2, err := ten.Open(context.Background(), OpenOptions{Profile: "live", Mode: contract.Duplex})
	if err != nil {
		t.Fatal(err)
	}
	sub2 := s2.Subscribe(queue.Reliable, 8)
	s2.Start()
	<-sub2.C()
	s2.Cancel()
	<-s2.Done()
	if st := ten.UpstreamLatency("p/live"); st.Samples != 2 {
		t.Fatalf("profile session should also feed the upstream stats: %+v", st)
	}
	if st := candidateStats(t, ten, "live"); st.Samples != 0 || st.Failures != 0 {
		t.Fatalf("handshake-only probe changed route stats: %+v", st)
	}
}

// 真实调用里常见的顺序：先就绪（CtlReady），调用方后说话。按上游的统计照样记（口径是 Start → 就绪），
// 记的是握手时间，不是首字时间。
func TestUpstreamLatencyIsHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ten := tokenTenant(t)
		s, err := ten.Open(context.Background(), OpenOptions{Profile: "live", Mode: contract.Duplex})
		if err != nil {
			t.Fatal(err)
		}
		sub := s.Subscribe(queue.Reliable, 8)
		s.Start()
		if f := <-sub.C(); !f.IsControl(contract.CtlReady) {
			t.Fatalf("first frame %v", f)
		}
		if err := s.Send(t.Context(), contract.Control(contract.CtlInterrupt, nil)); err != nil {
			t.Fatal(err)
		}
		if f := <-sub.C(); !f.IsControl(contract.CtlInterrupt) {
			t.Fatalf("interrupt %v", f)
		}
		if f := <-sub.C(); !f.IsControl(contract.CtlTurnEnd) {
			t.Fatalf("turn end %v", f)
		}
		time.Sleep(100 * time.Millisecond) // 用户晚一点才说话，不计入握手或首字
		if err := s.Send(context.Background(), contract.Text("hi")); err != nil {
			t.Fatal(err)
		}
		if f := <-sub.C(); string(f.Data) != "hi" {
			t.Fatalf("echo %v", f)
		}
		s.CloseInput()
		<-s.Done()
		st := ten.UpstreamLatency("p/live")
		if st.Samples != 1 || st.Latency != 30*time.Millisecond {
			t.Fatalf("upstream stats %+v (want ~30ms handshake)", st)
		}
		if route := candidateStats(t, ten, "live"); route.Samples != 1 || route.Latency != 0 {
			t.Fatalf("echo answers immediately after input: %+v", route)
		}
	})
}
