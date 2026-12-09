package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

func echoProfile(upstream string) Profile {
	return Profile{Driver: "echo", Config: json.RawMessage(fmt.Sprintf(`{"upstream":%q}`, upstream))}
}

// Replace 整体换掉 profile：开着的会话继续用旧模型直到结束，新会话用新配置。
func TestReplaceKeepsOpenSessions(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"m":   echoProfile("old/m"),
		"old": echoProfile("old/x"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "m", Mode: contract.Duplex})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 16)
	s.Start()

	if err := ten.Replace(map[string]Profile{
		"m":   echoProfile("new/m"),
		"new": echoProfile("new/y"),
		"r":   {Route: &RouteConfig{Candidates: []string{"new"}}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 旧会话没被打断，还在用旧模型。
	if err := s.Send(context.Background(), contract.Text("still here")); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-sub.C():
		if string(f.Data) != "still here" {
			t.Fatalf("old session got %q", f.Data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old session stopped answering after Replace")
	}
	if sp, _ := s.Spec(); sp.Upstream != "old/m" || s.Info().Upstream != "old/m" {
		t.Errorf("old session spec = %+v", sp)
	}
	s.CloseInput()
	<-s.Done()
	if err := s.Err(); err != nil {
		t.Errorf("old session err = %v", err)
	}

	// 新会话用新配置；删掉的 profile 不能再开。
	if info, err := runOnce(t, ten, "m"); err != nil || info.Upstream != "new/m" {
		t.Errorf("new session: %+v %v", info, err)
	}
	if info, err := runOnce(t, ten, "r"); err != nil || info.Via != "new" {
		t.Errorf("route: %+v %v", info, err)
	}
	if _, err := ten.Open(context.Background(), OpenOptions{Profile: "old", Mode: contract.Unary}); !errors.Is(err, ErrUnknownProfile) {
		t.Errorf("removed profile: err = %v", err)
	}
	names := map[string]bool{}
	for _, p := range ten.Profiles() {
		names[p.Name] = true
	}
	if len(names) != 3 || !names["m"] || !names["new"] || !names["r"] {
		t.Errorf("profiles = %v", names)
	}
}

// 新配置有错就整体不换，旧配置照常可用。
func TestReplaceRejectsBadConfig(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"m": echoProfile("old/m")}})
	bad := []map[string]Profile{
		{"m": echoProfile("new/m"), "x": {Driver: "no-such-driver"}},
		{"m": echoProfile("new/m"), "r": {Route: &RouteConfig{Candidates: []string{"missing"}}}},
		{"m": {Driver: "echo", Config: json.RawMessage(`{"delay_ms":-1}`)}},
	}
	for i, p := range bad {
		if err := ten.Replace(p, nil); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
	if info, err := runOnce(t, ten, "m"); err != nil || info.Upstream != "old/m" {
		t.Errorf("after rejected replace: %+v %v", info, err)
	}
	ten.Close()
	if err := ten.Replace(map[string]Profile{"m": echoProfile("new/m")}, nil); err == nil {
		t.Error("replace on closed tenant should fail")
	}
}

// 「我的机器」名单也随 Replace 换。
func TestReplaceMyMachines(t *testing.T) {
	e := New(nil)
	profiles := map[string]Profile{
		"via-home": hopProfile(`{"node":"home"}`),
		"own":      {Route: &RouteConfig{Candidates: []string{"via-home"}, MinSecurity: contract.SecurityOwn}},
	}
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: profiles})
	if _, err := runOnce(t, ten, "own"); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("home not mine yet: err = %v", err)
	}
	if err := ten.Replace(profiles, []string{"home"}); err != nil {
		t.Fatal(err)
	}
	if _, err := runOnce(t, ten, "own"); err != nil {
		t.Fatalf("home is mine now: %v", err)
	}
}

// 并发的 Open / Profiles / Replace 不出数据竞争（配合 -race 跑）。
func TestReplaceConcurrent(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"m": echoProfile("v/0")}})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if i%2 == 0 {
					_, _ = runOnce(t, ten, "m")
				} else {
					_ = ten.Profiles()
					_ = ten.Lendable()
				}
			}
		}()
	}
	for i := range 50 {
		if err := ten.Replace(map[string]Profile{"m": echoProfile(fmt.Sprintf("v/%d", i+1))}, nil); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if info, err := runOnce(t, ten, "m"); err != nil || info.Upstream != "v/50" {
		t.Errorf("final: %+v %v", info, err)
	}
}
