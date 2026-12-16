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

// 宿主可以复用原配置来编辑下一版。只有 Replace 成功才能改变当前路线。
func TestRouteKeepsValidatedCandidates(t *testing.T) {
	candidates := []string{"a"}
	profiles := map[string]Profile{
		"a": echoProfile("p/a"), "b": echoProfile("p/b"),
		"r": {Route: &RouteConfig{Candidates: candidates}},
	}
	ten, err := New(nil).AddTenant(TenantConfig{ID: "t", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	candidates[0] = "b"
	if info, err := runOnce(t, ten, "r"); err != nil || info.Via != "a" {
		t.Errorf("after AddTenant: via %q, err %v", info.Via, err)
	}
	if err := ten.Replace(profiles); err != nil {
		t.Fatal(err)
	}
	candidates[0] = "a"
	if info, err := runOnce(t, ten, "r"); err != nil || info.Via != "b" {
		t.Errorf("after Replace: via %q, err %v", info.Via, err)
	}
}

func TestSpecIsASnapshot(t *testing.T) {
	ten, err := New(nil).AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"asr": {Driver: "echo", Config: json.RawMessage(`{"asr":true}`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	s, err := ten.Open(t.Context(), OpenOptions{Profile: "asr", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel()
	pi, _ := ten.Profile("asr")
	pi.Spec.Modes[0] = contract.ServerStream
	ten.Profiles()[0].Spec.AudioIn.Rate = 1
	sp, _ := s.Spec()
	sp.Transcribe.AnyLanguage = false
	again, _ := s.Spec()
	fresh, _ := ten.Profile("asr")
	for _, got := range []contract.Spec{again, *fresh.Spec} {
		if got.Modes[0] != contract.Unary || got.AudioIn.Rate != 16000 || !got.Transcribe.AnyLanguage {
			t.Fatalf("changed spec: modes %v, audio %+v, transcription %+v", got.Modes, got.AudioIn, got.Transcribe)
		}
	}
}

func TestOpenKeepsParamsUntilStart(t *testing.T) {
	ten, err := New(nil).AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"m": echoProfile("p/m")}})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	params := json.RawMessage(`{"max_tokens":2}`)
	s, err := ten.Open(t.Context(), OpenOptions{Profile: "m", Mode: contract.Unary, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel()
	copy(params, `{"max_tokens":1}`)
	sub := s.Subscribe(queue.Reliable, 4, contract.KindText)
	s.Start()
	if err := s.Send(t.Context(), contract.Text("abc")); err != nil {
		t.Fatal(err)
	}
	s.CloseInput()
	<-s.Done()
	if got := <-sub.C(); s.Err() != nil || string(got.Data) != "ab" {
		t.Fatalf("got %q, err %v", got.Data, s.Err())
	}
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
	}); err != nil {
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

// 配置的变化未必反映在公开的 Spec 中。换 driver 时，即使配置字节完全相同也要清空统计。
func TestReplaceIsolatesCandidateStats(t *testing.T) {
	sel := new(reverse)
	profiles := map[string]Profile{
		"a":     hopProfile(`{"delay_ms":1}`),
		"b":     hopProfile(`{"run_error":true}`),
		"route": {Route: &RouteConfig{Candidates: []string{"a", "b"}}},
	}
	ten, err := New(nil, WithSelector(sel)).AddTenant(TenantConfig{ID: "t", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	if _, err := runOnce(t, ten, "a"); err != nil {
		t.Fatal(err)
	}
	if info, err := runOnce(t, ten, "route"); err == nil || info.Via != "b" {
		t.Fatal("expected route failure through b")
	}
	a, b := candidateStats(t, ten, "a"), candidateStats(t, ten, "b")
	if a.Samples != 1 || a.Latency <= 0 || b.Failures != 1 {
		t.Fatal("missing original stats")
	}
	if err := ten.Replace(profiles); err != nil {
		t.Fatal(err)
	}
	if candidateStats(t, ten, "a") != (CandidateStats{}) || candidateStats(t, ten, "b") != (CandidateStats{}) {
		t.Fatal("新实例继承了重载前的延迟或连续失败")
	}

	// 直连会话已经启动，路线会话已经选好模型。两者都在换配置之后收尾。
	binding, _ := ten.BindProfile("a")
	oldA, err := binding.Open(t.Context(), OpenOptions{Profile: "a", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	oldA.Start()
	oldB, err := ten.Open(t.Context(), OpenOptions{Profile: "route", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	profiles["a"] = hopProfile(`{"delay_ms":0}`)
	profiles["b"] = Profile{Driver: "echo", Config: profiles["b"].Config}
	if err := ten.Replace(profiles); err != nil {
		t.Fatal(err)
	}
	if candidateStats(t, ten, "a") != (CandidateStats{}) || candidateStats(t, ten, "b") != (CandidateStats{}) {
		t.Fatal("replacement inherited unrelated stats")
	}
	if info, err := runOnce(t, ten, "route"); err != nil || info.Via != "b" {
		t.Fatal("new route did not reach replacement")
	}
	for _, c := range sel.seen {
		if c.CandidateStats != (CandidateStats{}) {
			t.Fatal("selector saw stats for old model")
		}
	}
	newB := candidateStats(t, ten, "b")
	if newB.Samples != 1 {
		t.Fatal("new route missing first sample")
	}
	if err := oldA.Send(t.Context(), contract.Text("hi")); err != nil {
		t.Fatal(err)
	}
	oldA.CloseInput()
	oldB.Start()
	oldB.CloseInput()
	<-oldA.Done()
	<-oldB.Done()
	if oldA.Err() != nil || oldB.Err() == nil {
		t.Fatal("old sessions switched models")
	}
	if candidateStats(t, ten, "a") != (CandidateStats{}) || candidateStats(t, ten, "b") != newB {
		t.Fatal("late result or failure affected replacement")
	}
}

func TestReplaceIsolatesLateSamplesWithSameConfig(t *testing.T) {
	profiles := map[string]Profile{
		"m":     {Driver: "echo", Config: json.RawMessage(`{"upstream":"p/m","ready":true}`)},
		"route": {Route: &RouteConfig{Candidates: []string{"m"}}},
	}
	ten := openTenant(t, nil, profiles)
	defer ten.Close()
	open := func() *Session {
		t.Helper()
		s, err := ten.Open(t.Context(), OpenOptions{Profile: "route", Mode: contract.Duplex})
		if err != nil {
			t.Fatal(err)
		}
		sub := s.Subscribe(queue.Reliable, 8)
		defer sub.Close()
		s.Start()
		if f := <-sub.C(); !f.IsControl(contract.CtlReady) {
			t.Fatal(f)
		}
		if err := s.Send(t.Context(), contract.Text("hi")); err != nil {
			t.Fatal(err)
		}
		if f := <-sub.C(); string(f.Data) != "hi" {
			t.Fatal(f)
		}
		return s
	}
	finish := func(s *Session) {
		t.Helper()
		s.CloseInput()
		<-s.Done()
		if s.Err() != nil {
			t.Fatal(s.Err())
		}
	}
	check := func(want int) {
		t.Helper()
		if n, u := candidateStats(t, ten, "m").Samples, ten.UpstreamLatency("p/m").Samples; n != want || u != want {
			t.Fatalf("候选样本 %d，握手样本 %d，均应为 %d", n, u, want)
		}
	}
	finish(open())
	check(1)
	old := open()
	if err := ten.Replace(map[string]Profile{"m": {Driver: "not-registered"}}); err == nil {
		t.Fatal("配置应被拒绝")
	}
	check(1)
	if err := ten.Replace(profiles); err != nil {
		t.Fatal(err)
	}
	check(0)
	finish(open())
	check(1)
	finish(old)
	check(1)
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
		if err := ten.Replace(p); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
	if info, err := runOnce(t, ten, "m"); err != nil || info.Upstream != "old/m" {
		t.Errorf("after rejected replace: %+v %v", info, err)
	}
	ten.Close()
	if err := ten.Replace(map[string]Profile{"m": echoProfile("new/m")}); err == nil {
		t.Error("replace on closed tenant should fail")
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
				}
			}
		}()
	}
	for i := range 50 {
		if err := ten.Replace(map[string]Profile{"m": echoProfile(fmt.Sprintf("v/%d", i+1))}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if info, err := runOnce(t, ten, "m"); err != nil || info.Upstream != "v/50" {
		t.Errorf("final: %+v %v", info, err)
	}
}
