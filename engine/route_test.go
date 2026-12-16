package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// hop 是测试专用 driver：delay 是每帧延迟，run_error 让它一开跑就出错。不模拟任何厂商。
type hop struct{}

type hopModel struct {
	cfg struct {
		DelayMS  int  `json:"delay_ms"`
		RunError bool `json:"run_error"`
	}
}

func (hop) Open(raw json.RawMessage) (contract.Model, error) {
	m := &hopModel{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m.cfg); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *hopModel) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.Duplex}}
}

func (m *hopModel) Run(ctx context.Context, c contract.Call) error {
	if m.cfg.RunError {
		return errors.New("hop: broken")
	}
	for f := range c.In {
		time.Sleep(time.Duration(m.cfg.DelayMS) * time.Millisecond)
		if err := c.Out.Put(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func init() { contract.Register("engine-test-hop", hop{}) }

func hopProfile(cfg string) Profile {
	return Profile{Driver: "engine-test-hop", Config: json.RawMessage(cfg)}
}

func runOnce(t *testing.T, ten *Tenant, profile string) (SessionInfo, error) {
	t.Helper()
	s, err := ten.Open(context.Background(), OpenOptions{Profile: profile, Mode: contract.Unary, Caller: "tester"})
	if err != nil {
		return SessionInfo{}, err
	}
	sub := s.Subscribe(queue.Reliable, 16)
	s.Start()
	_ = s.Send(context.Background(), contract.Text("hi"))
	s.CloseInput()
	for range sub.C() {
	}
	<-s.Done()
	return s.Info(), s.Err()
}

// 从公开的路线摘要读候选统计，和调用方看到的口径一致。
func candidateStats(t *testing.T, ten *Tenant, name string) CandidateStats {
	t.Helper()
	info, ok := ten.Profile("route")
	if ok && info.Route != nil {
		for _, c := range info.Route.Candidates {
			if c.Profile == name {
				return c.CandidateStats
			}
		}
	}
	t.Fatalf("missing candidate %q", name)
	return CandidateStats{}
}

// 路线是普通 profile 之外多出来的一个名字：会话信息里记着实际走的候选，列表里带候选和它们的表现。
func TestRouteVia(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{
		ID: "t",
		Profiles: map[string]Profile{
			"a": hopProfile(`{}`),
			"b": hopProfile(`{}`),
			"r": {Route: &RouteConfig{Candidates: []string{"a", "b"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := runOnce(t, ten, "r")
	if err != nil || info.Profile != "r" || info.Via != "a" || info.Caller != "tester" {
		t.Fatalf("route: %+v %v", info, err)
	}
	info, err = runOnce(t, ten, "a")
	if err != nil || info.Via != "" {
		t.Fatalf("plain profile: %+v %v", info, err)
	}
	var found bool
	for _, p := range ten.Profiles() {
		if p.Name == "r" {
			found = true
			if p.Route == nil || len(p.Route.Candidates) != 2 || p.Route.Candidates[0].Profile != "a" || p.Route.Candidates[0].Samples == 0 {
				t.Fatalf("route info = %+v", p.Route)
			}
		}
	}
	if !found {
		t.Fatal("route missing from Profiles()")
	}
}

func TestRouteConfigErrors(t *testing.T) {
	e := New(nil)
	for name, profiles := range map[string]map[string]Profile{
		"empty":   {"r": {Route: &RouteConfig{}}},
		"missing": {"r": {Route: &RouteConfig{Candidates: []string{"nope"}}}},
		"nested": {
			"a": hopProfile(`{}`),
			"b": {Route: &RouteConfig{Candidates: []string{"a"}}},
			"r": {Route: &RouteConfig{Candidates: []string{"b"}}},
		},
		"both": {"r": {Driver: "engine-test-hop", Route: &RouteConfig{Candidates: []string{"r"}}}},
	} {
		if _, err := e.AddTenant(TenantConfig{ID: name, Profiles: profiles}); err == nil {
			t.Errorf("%s: config accepted", name)
		}
	}
}

// 默认选法：先把每个候选都试一次，之后挑快的；快的那条变慢就换走。
func TestLatencySelectorSwitches(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{
		ID: "t",
		Profiles: map[string]Profile{
			"direct": hopProfile(`{"delay_ms":40}`),
			"via-b":  hopProfile(`{"delay_ms":1}`),
			"r":      {Route: &RouteConfig{Candidates: []string{"direct", "via-b"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var vias []string
	for range 4 {
		info, err := runOnce(t, ten, "r")
		if err != nil {
			t.Fatal(err)
		}
		vias = append(vias, info.Via)
	}
	// 第一二次各试一条（配置顺序），之后都走快的 via-b。
	if vias[0] != "direct" || vias[1] != "via-b" || vias[2] != "via-b" || vias[3] != "via-b" {
		t.Fatalf("vias = %v", vias)
	}
	// via-b 变慢：直接改它的配置（同一个模型实例）。一次明显变慢就该翻转。
	ten.profiles().models["via-b"].model.(*hopModel).cfg.DelayMS = 120
	if info, _ := runOnce(t, ten, "r"); info.Via != "via-b" {
		t.Fatalf("slow run went via %q", info.Via)
	}
	if info, _ := runOnce(t, ten, "r"); info.Via != "direct" {
		t.Fatalf("after slowdown went via %q, want direct", info.Via)
	}
}

func TestLatencySelectorCooldown(t *testing.T) {
	now := time.Unix(1000, 0)
	s := LatencySelector{Now: func() time.Time { return now }}
	fresh := now.Add(-time.Second)
	cands := []Candidate{
		{Profile: "fast-but-failed", CandidateStats: CandidateStats{Latency: time.Millisecond, Samples: 3, LastUsed: fresh, Failures: 1, FailedAt: fresh}},
		{Profile: "slow", CandidateStats: CandidateStats{Latency: time.Second, Samples: 3, LastUsed: fresh}},
		{Profile: "stale", CandidateStats: CandidateStats{Latency: 2 * time.Second, Samples: 3, LastUsed: now.Add(-time.Hour)}},
	}
	got := s.Order("r", cands)
	if got[0].Profile != "stale" || got[1].Profile != "slow" || got[2].Profile != "fast-but-failed" {
		t.Fatalf("order = %v %v %v", got[0].Profile, got[1].Profile, got[2].Profile)
	}
	now = now.Add(time.Minute) // 冷却过了，又按延迟排
	cands[2].LastUsed = now
	got = s.Order("r", cands)
	if got[0].Profile != "fast-but-failed" {
		t.Fatalf("after cooldown first = %s", got[0].Profile)
	}
}

func TestRunFailureCounts(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"x":     hopProfile(`{"run_error":true}`),
		"route": {Route: &RouteConfig{Candidates: []string{"x"}}},
	}})
	defer ten.Close()
	if _, err := runOnce(t, ten, "x"); err == nil {
		t.Fatal("want error")
	}
	if st := candidateStats(t, ten, "x"); st.Failures != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestReadyThenErrorCountsAsRouteFailure(t *testing.T) {
	rec := new(recorder)
	ten, err := New(rec).AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"x":     {Driver: "engine-test-failing"},
		"route": {Route: &RouteConfig{Candidates: []string{"x"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer ten.Close()
	if _, err := runOnce(t, ten, "x"); err == nil {
		t.Fatal("want error after ready")
	}
	_, stats, _ := rec.only(t)
	if stats.FirstOutput <= 0 || stats.FramesOut != 1 {
		t.Fatalf("ready should still count as an output frame: %+v", stats)
	}
	if st := candidateStats(t, ten, "x"); st.Samples != 0 || st.Failures != 1 {
		t.Fatalf("ready should not count as a result: %+v", st)
	}
}

// 换掉选法：Selector 决定谁先；它塞进路线以外的候选会被忽略，一个都不留则开会话失败。
type reverse struct{ seen []Candidate }

func (r *reverse) Order(_ string, c []Candidate) []Candidate {
	r.seen = c
	out := make([]Candidate, len(c))
	for i := range c {
		out[i] = c[len(c)-1-i]
	}
	return out
}

type fixed []Candidate

func (f fixed) Order(string, []Candidate) []Candidate { return f }

func TestCustomSelector(t *testing.T) {
	sel := &reverse{}
	e := New(nil, WithSelector(sel))
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"a": hopProfile(`{}`), "b": hopProfile(`{}`), "c": hopProfile(`{}`),
		"r": {Route: &RouteConfig{Candidates: []string{"a", "b", "c"}}},
	}})
	info, err := runOnce(t, ten, "r")
	if err != nil || info.Via != "c" || len(sel.seen) != 3 {
		t.Fatalf("via %q, seen %d, err %v", info.Via, len(sel.seen), err)
	}

	for name, sel := range map[string]Selector{
		"drops all":       fixed(nil),
		"outside profile": fixed{{Profile: "elsewhere"}},
	} {
		e := New(nil, WithSelector(sel))
		ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
			"a": hopProfile(`{}`), "elsewhere": hopProfile(`{}`),
			"r": {Route: &RouteConfig{Candidates: []string{"a"}}},
		}})
		if _, err := runOnce(t, ten, "r"); !errors.Is(err, ErrNoRoute) {
			t.Errorf("%s: err = %v, want ErrNoRoute", name, err)
		}
	}
}

// 候选可以藏起来：列表里只有路线和普通 profile；藏起来的仍能按名字直接调，路线本身不能藏。
func TestHiddenCandidates(t *testing.T) {
	e := New(nil)
	hidden := func(cfg string) Profile { p := hopProfile(cfg); p.Hidden = true; return p }
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"m@a":   hidden(`{}`),
		"m@b":   hidden(`{}`),
		"m":     {Route: &RouteConfig{Candidates: []string{"m@a", "m@b"}}},
		"plain": hopProfile(`{}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ten.Profiles() {
		names = append(names, p.Name)
	}
	if len(names) != 2 || names[0] != "m" || names[1] != "plain" {
		t.Fatalf("列表 = %v，应只有路线和普通 profile", names)
	}
	if info, err := runOnce(t, ten, "m@b"); err != nil || info.Profile != "m@b" {
		t.Fatalf("按名字调藏起来的：%+v %v", info, err)
	}
	if _, ok := ten.Profile("m@a"); !ok {
		t.Fatal("藏起来的 profile 仍应能按名字查到")
	}
	if _, err := e.AddTenant(TenantConfig{ID: "bad", Profiles: map[string]Profile{
		"x": hopProfile(`{}`), "r": {Route: &RouteConfig{Candidates: []string{"x"}}, Hidden: true},
	}}); err == nil {
		t.Fatal("路线不能藏")
	}
}
