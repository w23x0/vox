package routing

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

func measured(ms int) Delay          { return Delay{time.Duration(ms) * time.Millisecond, Measured} }
func sample(first, final int) Timing { return Timing{First: measured(first), Final: measured(final)} }
func options() (Demand, []Path) {
	src := Source{Session: "game", Origin: "A", Track: "a1"}
	d := Demand{Source: src, Receiver: "B", Language: "en"}
	hop := func(from, to string, k Content, ms int) Hop {
		return Hop{From: from, To: to, Supports: k, Allowed: k, Delay: measured(ms)}
	}
	model := func(at string, p Payment) *Model {
		return &Model{At: at, Name: "live", Payment: p, Available: true, Authorized: true}
	}
	return d, []Path{
		{ID: "game", Source: src, Language: "en", Voice: []Hop{hop("A", "B", Voice, 180)}, Model: model("B", Own), Elapsed: sample(20, 80)},
		{ID: "relay", Source: src, Language: "en", Model: model("A", Own), Elapsed: sample(55, 110), Text: []Hop{hop("A", "S", Captions, 30), hop("S", "B", Captions, 40)}},
		{ID: "server", Source: src, Language: "en", Voice: []Hop{hop("A", "S", Voice, 50)}, Model: model("S", Service), Elapsed: sample(30, 80), Text: []Hop{hop("S", "B", Captions, 40)}},
	}
}

func TestChoose(t *testing.T) {
	d, p := options()
	check := func(want int) Decision {
		t.Helper()
		plan, err := Choose(d, p)
		if plan.Index != want || (want >= 0 && err != nil) || (want < 0 && !errors.Is(err, ErrNoRoute)) || plan.Reason == "" {
			t.Fatalf("want %d, got %+v %v", want, plan, err)
		}
		return plan
	}
	plan := check(2) // B 调模型最快，游戏传原声慢
	if got := plan.Paths[2].Timing; got.First.Duration != 120*time.Millisecond || got.Final.Duration != 170*time.Millisecond || got.First.Basis != Estimated {
		t.Fatal(got)
	}
	p[2].Voice[0].Allowed = Captions
	plan = check(1)
	if !strings.Contains(plan.Paths[2].Excluded, "授权") {
		t.Fatal(plan)
	}
	p[1].Text[1].Supports = Control
	check(0)
	p[0].Voice[0].Supports = 0
	check(-1)
	p[2].Voice[0].Allowed = Voice
	p[2].Model.Payment = Delegated
	check(2)
	p[2].Model.Authorized = false
	check(-1)
}

func TestEndToEnd(t *testing.T) {
	d, p := options()
	// 完整同源样本覆盖估算。两条一样快时比较定稿，缺数据时不计作零。
	p[0].Observed = sample(100, 113)
	p[1].Observed = sample(100, 112)
	p[2].Text[0].Delay = Delay{}
	plan, err := Choose(d, p)
	if err != nil || plan.Index != 1 || plan.Paths[2].Timing.First.Known() || plan.Paths[1].Timing.First.Basis != Measured {
		t.Fatalf("%+v %v", plan, err)
	}
	p[1].Model = nil // 原声在 A 已经有译文
	plan, err = Choose(d, p[1:2])
	if err != nil || plan.Index != 0 {
		t.Fatal(plan, err)
	}
	p[2].Voice[0].Delay = Delay{}
	plan, err = Choose(d, p[2:])
	if err != nil || plan.Index != 0 || !strings.Contains(plan.Reason, "未知") {
		t.Fatal(plan, err)
	}
}

func TestRejectEvenWithGoodTiming(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Path)
	}{
		{"session", func(p *Path) { p.Source.Session = "other" }},
		{"unknown speaker", func(p *Path) { p.Source.Speaker = "A" }},
		{"different track", func(p *Path) { p.Source.Track = "mixed" }},
		{"wrong language", func(p *Path) { p.Language = "es" }},
		{"unreachable", func(p *Path) { p.Text[0].To = "C" }},
		{"forbidden sender", func(p *Path) { p.Voice[0].From = "B" }},
		{"only captions", func(p *Path) { p.Voice[0].Supports = Captions }},
		{"no transmission", func(p *Path) { p.Text[0].Allowed = 0 }},
		{"no model", func(p *Path) { p.Model = nil }},
		{"no quota", func(p *Path) { p.Model.Payment = "" }},
		{"wrong party", func(p *Path) { p.Model.Payment = Own }},
		{"offline", func(p *Path) { p.Model.Available = false }},
		{"negative", func(p *Path) { p.Elapsed.First = measured(-1) }},
		{"bad timing", func(p *Path) { p.Observed = sample(11, 5) }},
		{"missing basis", func(p *Path) { p.Text[0].Delay = Delay{Duration: 30} }},
		{"overflow", func(p *Path) { p.Text[0].Delay = Delay{Duration: math.MaxInt64, Basis: Estimated} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, p := options()
			p[2].Observed = sample(1, 2)
			tc.change(&p[2])
			plan, err := Choose(d, p[2:])
			if !errors.Is(err, ErrNoRoute) || plan.Index != -1 || plan.Paths[0].Excluded == "" {
				t.Fatal(plan, err)
			}
		})
	}
}

func TestObserve(t *testing.T) {
	var tm Timing
	c := contract.Caption{Role: contract.CaptionSource, Text: "你好", ID: "x"}
	tm.Observe(c, 0)
	c.Role = contract.CaptionTarget
	c.Text = " "
	tm.Observe(c, time.Millisecond)
	c.Text = "Hi"
	tm.Observe(c, 10*time.Millisecond)
	tm.Observe(c, 15*time.Millisecond)
	if tm.First != measured(10) || tm.Final.Known() {
		t.Fatal(tm)
	}
	c.Final = true
	tm.Observe(c, 20*time.Millisecond)
	tm.Observe(c, 25*time.Millisecond)
	if tm != sample(10, 20) {
		t.Fatal(tm)
	}
}
