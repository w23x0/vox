package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// hop 是测试专用 driver：假装是「经某台机器」的一条路。node 非空时声明 Spec.Node；
// prepare 可以失败、可以报远端那一段的安全等级；delay 是首帧延迟。不模拟任何厂商。
type hop struct{}

type hopModel struct {
	cfg struct {
		Node     string            `json:"node"`
		Fail     bool              `json:"fail"`
		Remote   contract.Security `json:"remote"`
		DelayMS  int               `json:"delay_ms"`
		RunError bool              `json:"run_error"`
	}
	prepared *atomic.Int32
	closed   *atomic.Int32
}

var hopPrepared, hopClosed atomic.Int32

func (hop) Open(raw json.RawMessage) (contract.Model, error) {
	m := &hopModel{prepared: &hopPrepared, closed: &hopClosed}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m.cfg); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *hopModel) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.Duplex}, Node: m.cfg.Node}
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

func (m *hopModel) Prepare(ctx context.Context, _ contract.PrepareOptions) (contract.Prepared, error) {
	if m.cfg.Fail {
		return nil, errors.New("hop: unreachable")
	}
	m.prepared.Add(1)
	return hopPrep{m}, nil
}

type hopPrep struct{ *hopModel }

func (p hopPrep) Route() contract.Route {
	return contract.Route{Security: p.cfg.Remote}
}
func (p hopPrep) Close() error { p.closed.Add(1); return nil }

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

func TestRouteSecurityAndFallback(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{
		ID:         "t",
		MyMachines: []string{"home"},
		Profiles: map[string]Profile{
			"direct":   hopProfile(`{}`),
			"via-home": hopProfile(`{"node":"home","remote":"direct"}`),
			"via-bob":  hopProfile(`{"node":"bob"}`),
			"dead":     hopProfile(`{"node":"home","fail":true}`),
			"relayed":  hopProfile(`{"node":"home","remote":"other"}`), // 自己的机器又经别人转了一手
			"own-only": {Route: &RouteConfig{Candidates: []string{"via-bob", "dead", "via-home"}, MinSecurity: contract.SecurityOwn}},
			"strict":   {Route: &RouteConfig{Candidates: []string{"via-bob", "relayed"}, MinSecurity: contract.SecurityOwn}},
			"any":      {Route: &RouteConfig{Candidates: []string{"via-bob"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// via-bob 低于 own 被过滤；dead 准备失败；落到 via-home。
	info, err := runOnce(t, ten, "own-only")
	if err != nil {
		t.Fatal(err)
	}
	if info.Profile != "own-only" || info.Via != "via-home" || info.Node != "home" || info.Security != contract.SecurityOwn || info.Caller != "tester" {
		t.Fatalf("info = %+v", info)
	}

	// relayed 第一跳是自己的机器，但远端报的那一段是 other：整条路线 other，不够 own。
	if _, err := runOnce(t, ten, "strict"); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("strict: err = %v, want ErrNoRoute", err)
	}
	if hopPrepared.Load() != hopClosed.Load() {
		t.Fatalf("prepared %d, closed %d: a prepared model leaked", hopPrepared.Load(), hopClosed.Load())
	}

	info, err = runOnce(t, ten, "any")
	if err != nil || info.Security != contract.SecurityOther || info.Node != "bob" {
		t.Fatalf("any: %+v %v", info, err)
	}
	info, err = runOnce(t, ten, "direct")
	if err != nil || info.Security != contract.SecurityDirect || info.Node != "" || info.Via != "" {
		t.Fatalf("direct: %+v %v", info, err)
	}

	// 路线也出现在 profile 列表里，带上候选的安全等级。
	var found bool
	for _, p := range ten.Profiles() {
		if p.Name == "own-only" {
			found = true
			if p.Route == nil || len(p.Route.Candidates) != 3 || p.Route.Candidates[0].Security != contract.SecurityOther {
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
		ID: "t", MyMachines: []string{"b"},
		Profiles: map[string]Profile{
			"direct": hopProfile(`{"delay_ms":40}`),
			"via-b":  hopProfile(`{"node":"b","delay_ms":1}`),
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
	ten.models["via-b"].model.(*hopModel).cfg.DelayMS = 120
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

// 代送时按整段（听的人那段取平均）排：X 离一个听众很远但平均更近，排在前面；
// 缺某个听的人的数的排在有数的后面，冷却中的最后。
func TestLatencySelectorDeliver(t *testing.T) {
	now := time.Unix(1000, 0)
	s := LatencySelector{Now: func() time.Time { return now }}
	ms := time.Millisecond
	stats := func(rtt time.Duration, down map[string]time.Duration) CandidateStats {
		return CandidateStats{Model: 100 * ms, ModelSamples: 1, RTT: rtt, RTTSamples: 1, Relay: true, ListenerRTT: down}
	}
	x := Candidate{Profile: "x", Node: "nx", Deliver: true, CandidateStats: stats(10*ms, map[string]time.Duration{"b": 20 * ms, "c": 400 * ms})}
	y := Candidate{Profile: "y", Node: "ny", Deliver: true, CandidateStats: stats(50*ms, map[string]time.Duration{"b": 200 * ms, "c": 200 * ms})}
	part := Candidate{Profile: "part", Node: "np", Deliver: true, CandidateStats: stats(ms, map[string]time.Duration{"b": ms})}
	cool := y
	cool.Profile, cool.RTT, cool.Failures, cool.FailedAt = "cool", ms, 1, now
	if lx, _ := LegsOf(x, x.ListenerRTT); lx.Total() != 210*ms || lx.Worst() != 305*ms {
		t.Fatalf("x total %v worst %v", lx.Total(), lx.Worst())
	}
	got := s.Order("r", []Candidate{cool, part, y, x})
	var order []string
	for _, c := range got {
		order = append(order, c.Profile)
	}
	if strings.Join(order, ",") != "x,y,part,cool" {
		t.Fatalf("order = %v", order)
	}
}

func TestRunFailureCounts(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"x": hopProfile(`{"run_error":true}`)}})
	if _, err := runOnce(t, ten, "x"); err == nil {
		t.Fatal("want error")
	}
	if st := ten.stats.get("x"); st.Failures != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

// 换掉选法：安全等级的过滤仍在前面。
type reverse struct{ seen []Candidate }

func (r *reverse) Order(_ string, c []Candidate) []Candidate {
	r.seen = c
	out := make([]Candidate, len(c))
	for i := range c {
		out[i] = c[len(c)-1-i]
	}
	return out
}

func TestCustomSelector(t *testing.T) {
	sel := &reverse{}
	e := New(nil, WithSelector(sel))
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"a": hopProfile(`{}`), "b": hopProfile(`{}`), "c": hopProfile(`{"node":"stranger"}`),
		"r": {Route: &RouteConfig{Candidates: []string{"a", "b", "c"}, MinSecurity: contract.SecurityOwn}},
	}})
	info, err := runOnce(t, ten, "r")
	if err != nil || info.Via != "b" || len(sel.seen) != 2 {
		t.Fatalf("via %q, seen %d, err %v", info.Via, len(sel.seen), err)
	}
}

// 候选可以藏起来：列表里只有路线。别的机器来调时只用本机自己的模型，不再经任何机器转。
func TestHiddenCandidatesAndCaller(t *testing.T) {
	e := New(nil)
	hidden := func(cfg string) Profile { p := hopProfile(cfg); p.Hidden = true; return p }
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"m@local": hidden(`{}`),
		"m@peer":  hidden(`{"node":"peer"}`),
		"m":       {Route: &RouteConfig{Candidates: []string{"m@peer", "m@local"}}},
		"only":    hidden(`{"node":"peer"}`),
		"o":       {Route: &RouteConfig{Candidates: []string{"only"}}},
		"plain":   hopProfile(`{"node":"peer"}`),
		"m@other": hidden(`{"node":"other"}`),
		"x":       {Route: &RouteConfig{Candidates: []string{"m@other", "m@local"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ten.Profiles() {
		names = append(names, p.Name)
	}
	if len(names) != 4 || names[0] != "m" || names[1] != "o" || names[2] != "plain" || names[3] != "x" {
		t.Fatalf("列表 = %v，应只有路线和普通 profile", names)
	}
	names = nil
	for _, p := range ten.Lendable() {
		names = append(names, p.Name)
		if p.Route != nil && (len(p.Route.Candidates) != 1 || p.Route.Candidates[0].Node != "") {
			t.Fatalf("借出的 %s 只该报本机候选：%+v", p.Name, p.Route.Candidates)
		}
	}
	if len(names) != 2 || names[0] != "m" || names[1] != "x" {
		t.Fatalf("借出列表 = %v，应只有 m、x（o、plain 只能经别的机器）", names)
	}

	// 本机调：路线按配置顺序先试经 peer 的。
	open := func(profile, caller string) (SessionInfo, error) {
		s, err := ten.Open(context.Background(), OpenOptions{Profile: profile, Mode: contract.Unary, Caller: caller, Lent: caller != ""})
		if err != nil {
			return SessionInfo{}, err
		}
		s.Cancel()
		<-s.Done()
		return s.Info(), nil
	}
	if info, err := open("m", ""); err != nil || info.Node != "peer" {
		t.Fatalf("本机调 m：%+v %v", info, err)
	}
	// 别的机器来调：只用本机候选，经谁转都不行（不只是经调用方自己）。
	for _, p := range []string{"m", "x"} {
		if info, err := open(p, "peer"); err != nil || info.Node != "" || info.Via != "m@local" {
			t.Fatalf("peer 调 %s：%+v %v", p, info, err)
		}
	}
	for _, p := range []string{"o", "plain"} {
		if _, err := open(p, "peer"); !errors.Is(err, ErrNoRoute) {
			t.Fatalf("peer 调 %s 应是 ErrNoRoute：%v", p, err)
		}
	}
	// 藏起来的仍能按名字直接调。
	if _, err := open("m@local", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddTenant(TenantConfig{ID: "bad", Profiles: map[string]Profile{
		"x": hopProfile(`{}`), "r": {Route: &RouteConfig{Candidates: []string{"x"}}, Hidden: true},
	}}); err == nil {
		t.Fatal("路线不能藏")
	}
}

// 三段拼法：本机调没有上行；缺「出第一个字」或经别的机器却没量过往返时不拼；总时长按听的人平均，Worst 按最慢的。
func TestLegsOf(t *testing.T) {
	ms := time.Millisecond
	if _, ok := LegsOf(Candidate{}, nil); ok {
		t.Fatal("no model sample should be incomplete")
	}
	l, ok := LegsOf(Candidate{CandidateStats: CandidateStats{Model: 900 * ms, ModelSamples: 1}}, map[string]time.Duration{"b": 60 * ms, "c": 100 * ms})
	if !ok || l.Up != 0 || l.Total() != 940*ms || l.Worst() != 950*ms {
		t.Fatalf("local: %+v %v", l, ok)
	}
	remote := Candidate{Node: "x", CandidateStats: CandidateStats{Model: 800 * ms, ModelSamples: 2}}
	if _, ok := LegsOf(remote, nil); ok {
		t.Fatal("remote without rtt should be incomplete")
	}
	remote.RTT, remote.RTTSamples = 40*ms, 1
	if l, ok := LegsOf(remote, nil); !ok || l.Total() != 820*ms {
		t.Fatalf("remote: %+v %v", l, ok)
	}
}
