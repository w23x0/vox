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

var voice = Info{Kind: Voice}

func options() (Demand, []Path) {
	src := Source{Session: "game", Origin: "A", Track: "a1"}
	d := Demand{Source: src, Receiver: "B", Want: Info{Kind: Captions, Language: "en"}}
	original := Original(src, voice)
	hop := func(id, from, to string, k Content, ms int) Hop {
		return Hop{ID: id, From: from, To: to, Supports: k, Allowed: k, Delay: measured(ms)}
	}
	model := func(at string, p Payment, first, final int) Model {
		return Model{At: at, Name: "live", Payment: p, Input: voice, Output: d.Want, Available: true, Authorized: true, Elapsed: sample(first, final)}
	}
	down := hop("out", "S", "B", Captions, 40)
	return d, []Path{
		{Input: original, Steps: []Step{hop("sound", "A", "B", Voice, 180), model("B", Own, 20, 80)}},
		{Input: original, Steps: []Step{model("A", Own, 55, 110), hop("text", "A", "S", Captions, 30), down}},
		{Input: original, Steps: []Step{hop("upload", "A", "S", Voice, 50), model("S", Service, 30, 80), down}},
	}
}

func changeHop(p Path, i int, f func(*Hop)) {
	h := p.Steps[i].(Hop)
	f(&h)
	p.Steps[i] = h
}
func changeModel(p Path, i int, f func(*Model)) {
	m := p.Steps[i].(Model)
	f(&m)
	p.Steps[i] = m
}

func TestChoose(t *testing.T) {
	d, p := options()
	check := func(want int) Decision {
		t.Helper()
		plan, err := Choose(d, p, nil)
		if plan.Index != want || (want >= 0 && err != nil) || (want < 0 && !errors.Is(err, ErrNoRoute)) || plan.Reason == "" {
			t.Fatalf("want %d, got %+v %v", want, plan, err)
		}
		return plan
	}
	plan := check(2)
	if got := plan.Paths[2].Timing; got.First.Duration != 120*time.Millisecond || got.Final.Duration != 170*time.Millisecond || got.First.Basis != Estimated {
		t.Fatal(got)
	}
	changeHop(p[2], 0, func(h *Hop) { h.Allowed = Captions })
	plan = check(1)
	if !strings.Contains(plan.Paths[2].Excluded, "授权") {
		t.Fatal(plan)
	}
	changeHop(p[1], 2, func(h *Hop) { h.Supports = Control })
	check(0)
	changeHop(p[0], 0, func(h *Hop) { h.Supports = 0 })
	check(-1)
	changeHop(p[2], 0, func(h *Hop) { h.Allowed = Voice })
	changeModel(p[2], 1, func(m *Model) { m.Payment = Delegated })
	check(2)
	changeModel(p[2], 1, func(m *Model) { m.Authorized = false })
	check(-1)
}

func TestEndToEnd(t *testing.T) {
	d, p := options()
	observed := Samples{p[0].ID(): sample(100, 113), p[1].ID(): sample(100, 112)}
	changeHop(p[2], 2, func(h *Hop) { h.Delay = Delay{} })
	plan, err := Choose(d, p, observed)
	if err != nil || plan.Index != 1 || plan.Paths[2].Timing.First.Known() || plan.Paths[1].Timing.First.Basis != Measured {
		t.Fatalf("%+v %v", plan, err)
	}
	p[1].Steps = p[1].Steps[1:]
	p[1].Input.Info = d.Want // 原声在 A 已经有译文
	p[1].Input.Elapsed = sample(20, 80)
	plan, err = Choose(d, p[1:2], observed)
	if err != nil || plan.Index != 0 || plan.Paths[0].Timing.First.Basis != Estimated {
		t.Fatal(plan, err)
	}
	changeHop(p[2], 0, func(h *Hop) { h.Delay = Delay{} })
	plan, err = Choose(d, p[2:], observed)
	if err != nil || plan.Index != 0 || !strings.Contains(plan.Reason, "未知") {
		t.Fatal(plan, err)
	}
}

func TestRejectEvenWithGoodTiming(t *testing.T) {
	hop := func(i int, f func(*Hop)) func(*Path) { return func(p *Path) { changeHop(*p, i, f) } }
	model := func(f func(*Model)) func(*Path) { return func(p *Path) { changeModel(*p, 1, f) } }
	for _, tc := range []struct {
		name   string
		change func(*Path)
	}{
		{"session", func(p *Path) { p.Input.Source.Session = "other" }},
		{"unknown speaker", func(p *Path) { p.Input.Source.Speaker = "A" }},
		{"different track", func(p *Path) { p.Input.Source.Track = "mixed" }},
		{"wrong language", model(func(m *Model) { m.Output.Language = "es" })},
		{"unreachable", hop(2, func(h *Hop) { h.To = "C" })},
		{"forbidden sender", hop(0, func(h *Hop) { h.From = "B" })},
		{"only captions", hop(0, func(h *Hop) { h.Supports = Captions })},
		{"no transmission", hop(2, func(h *Hop) { h.Allowed = 0 })},
		{"no model", func(p *Path) { p.Steps = []Step{p.Steps[0], p.Steps[2]} }},
		{"no quota", model(func(m *Model) { m.Payment = "" })},
		{"wrong party", model(func(m *Model) { m.Payment = Own })},
		{"wrong channel", model(func(m *Model) { m.Via = "other" })},
		{"offline", model(func(m *Model) { m.Available = false })},
		{"negative", model(func(m *Model) { m.Elapsed.First = measured(-1) })},
		{"missing basis", hop(2, func(h *Hop) { h.Delay = Delay{Duration: 30} })},
		{"overflow", hop(2, func(h *Hop) { h.Delay = Delay{Duration: math.MaxInt64, Basis: Estimated} })},
		{"bad step", func(p *Path) { p.Steps[1] = nil }},
		{"wrong input", model(func(m *Model) { m.Input.Kind = Image })},
		{"invalid initial delay", func(p *Path) { p.Input.Elapsed = sample(4, 2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, p := options()
			tc.change(&p[2])
			plan, err := Choose(d, p[2:], Samples{p[2].ID(): sample(1, 2)})
			if !errors.Is(err, ErrNoRoute) || plan.Index != -1 || plan.Paths[0].Excluded == "" {
				t.Fatal(plan, err)
			}
		})
	}
	d, p := options()
	bad := Samples{p[0].ID(): sample(11, 5)}
	if _, err := Choose(d, p[:1], bad); err == nil || bad.Valid() {
		t.Fatal("bad observation accepted")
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

func TestCommonUnknownElapsed(t *testing.T) {
	d, p := options()
	// 已有输入的前段未知，剩余各段均可比较。
	for i := range p {
		p[i].Input.Elapsed = Timing{}
	}
	check := func(want int) {
		t.Helper()
		got, err := Choose(d, p, nil)
		if err != nil || got.Index != want || got.Paths[want].Timing != (Timing{}) || !strings.Contains(got.Reason, "未知") {
			t.Fatal(got, err)
		}
	}
	check(2)
	p[2].Input.ID = "another-copy"
	check(1)
	// 共同的本地转换也没有样本。不同模型不可据此宣称更快。
	p = []Path{p[1], {Input: p[1].Input, Steps: []Step{p[1].Steps[0], p[1].Steps[1], p[1].Steps[2]}}}
	for _, path := range p {
		changeModel(path, 0, func(m *Model) { m.Elapsed = Timing{} })
	}
	changeHop(p[1], 1, func(h *Hop) { h.ID = "faster"; h.Delay = measured(5) })
	check(1)
	changeModel(p[1], 0, func(m *Model) { m.Name = "another-model" })
	check(0)
	changeModel(p[1], 0, func(m *Model) { m.Name = "live" })
	changeHop(p[1], 1, func(h *Hop) { h.Allowed = 0 })
	check(0)
}

func TestPartialReceiptDoesNotEraseConsistentSegmentTime(t *testing.T) {
	d, p := options()
	path := p[2]
	estimated := func(ms int) Delay { return Delay{Duration: measured(ms).Duration, Basis: Estimated} }
	for _, tc := range []struct{ given, want Timing }{
		{Timing{First: measured(100)}, Timing{First: measured(100), Final: estimated(170)}},
		{Timing{Final: measured(200)}, Timing{First: estimated(120), Final: measured(200)}},
		{Timing{First: measured(200)}, Timing{First: measured(200)}},
		{Timing{Final: measured(100)}, Timing{Final: measured(100)}},
	} {
		plan, err := Choose(d, []Path{path}, Samples{path.ID(): tc.given})
		if err != nil || plan.Paths[0].Timing != tc.want {
			t.Fatal(plan, err)
		}
	}
}
