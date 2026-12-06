package engine

import (
	"context"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

// fakeRecv 是测试用的收字方，不连网。
type fakeRecv struct{ id string }

func (r fakeRecv) Node() string                                  { return r.id }
func (r fakeRecv) Open(context.Context) (contract.Pusher, error) { return nil, context.Canceled }
func (r fakeRecv) Ping(context.Context) (time.Duration, error)   { return 0, context.Canceled }
func (r fakeRecv) Delegate(x string) (contract.Delegation, error) {
	return contract.Delegation{Node: r.id}, nil
}

// 整段延迟排序：本机（A）、中继（R）、收字方自己（B）三条路，按 T(X) = 到 X + X 出字 + X 到收字方 选；
// 缺数据的排在有数据的后面、保持配置顺序；最近失败的最后。
func TestDeliverOrder(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"a":     hopProfile(`{}`),
		"r":     hopProfile(`{"node":"R"}`),
		"b":     hopProfile(`{"node":"B"}`),
		"route": {Route: &RouteConfig{Candidates: []string{"a", "r", "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const ms = time.Millisecond
	recv := []contract.Receiver{fakeRecv{"B"}}
	cands := func() []Candidate {
		var out []Candidate
		for _, p := range []string{"a", "r", "b"} {
			var node string
			if s := specOf(ten.models[p].model); s != nil {
				node = s.Node
			}
			out = append(out, Candidate{Profile: p, Node: node, CandidateStats: ten.stats.get(p)})
		}
		return out
	}
	names := func(cs []Candidate) string {
		var s string
		for _, c := range cs {
			s += c.Profile
		}
		return s
	}
	// 什么都没量过：配置顺序，本机在前。
	if got := names(ten.deliverOrder(cands(), recv)); got != "arb" {
		t.Fatalf("no data: %s", got)
	}
	// 本机：出字 500，A→B 往返 200 → 600。
	ten.stats.sampleModel("a", 500*ms)
	ten.dstats.setRecv("B", 200*ms)
	if got := names(ten.deliverOrder(cands(), recv)); got != "arb" {
		t.Fatalf("only local known: %s", got)
	}
	// 中继：A→R 往返 40，出字 300，R→B 往返 60 → 20+300+30 = 350，比本机快。
	ten.stats.sampleModel("r", 300*ms)
	ten.stats.sampleRTT("r", 40*ms, time.Now())
	ten.dstats.setDown("r", "B", 60*ms)
	if got := names(ten.deliverOrder(cands(), recv)); got != "rab" {
		t.Fatalf("relay faster: %s", got)
	}
	// B 自己调：A→B 往返 200，出字 100，没有最后一段 → 100+100 = 200，最快。
	ten.stats.sampleModel("b", 100*ms)
	ten.stats.sampleRTT("b", 200*ms, time.Now())
	if got := names(ten.deliverOrder(cands(), recv)); got != "bra" {
		t.Fatalf("receiver itself fastest: %s", got)
	}
	l, ok := ten.legsFor(cands()[2], recv)
	if !ok || l.Total() != 200*ms || l.Down["B"] != 0 {
		t.Fatalf("legs b = %+v %v", l, ok)
	}
	// B 刚失败过：排最后。
	ten.stats.fail("b", time.Now())
	if got := names(ten.deliverOrder(cands(), recv)); got != "rab" {
		t.Fatalf("failed last: %s", got)
	}
}

// 交给别的机器调时，准备那一步把委托交给它；本机调时不交（会话自己推）。
func TestDeliverDelegatesOnPrepare(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{
		"a": hopProfile(`{}`),
		"r": hopProfile(`{"node":"R"}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	recv := []contract.Receiver{fakeRecv{"B"}}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "r", Mode: contract.Unary, Deliver: recv})
	if err != nil {
		t.Fatal(err)
	}
	if s.first != "R" || s.Info().Node != "R" || len(s.Info().Deliver) != 1 || hopDeliver.Load() != 1 {
		t.Fatalf("remote: first %q info %+v", s.first, s.Info())
	}
	s.Cancel()
	s, err = ten.Open(context.Background(), OpenOptions{Profile: "a", Mode: contract.Unary, Deliver: recv})
	if err != nil {
		t.Fatal(err)
	}
	if s.first != "" || len(s.recv) != 1 || hopDeliver.Load() != 0 {
		t.Fatalf("local: first %q recv %v", s.first, s.recv)
	}
	s.Cancel()
}
