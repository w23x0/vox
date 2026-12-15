package routing

import (
	"errors"
	"fmt"
	"slices"
	"testing"
)

func conversation() (Demand, Network) {
	d, paths := options()
	m := func(at string) Model {
		return Model{At: at, Name: "own", Input: voice, Output: d.Want, Payment: Own, Available: true, Authorized: true, Elapsed: sample(90, 160)}
	}
	remote := paths[2].Steps[1].(Model)
	remote.Elapsed = sample(40, 120)
	remote.Via = "voice"
	ch := func(id, from, to string, kind Content, ms int) Hop {
		return Hop{ID: id, From: from, To: to, Supports: kind, Allowed: kind, Delay: measured(ms)}
	}
	return d, Network{
		Inputs: []Input{
			{ID: "received", At: "B", Info: voice, Source: d.Source, Elapsed: sample(80, 80)},
			Original(d.Source, voice),
		},
		Channels: []Hop{
			ch("peer", "A", "B", Captions, 70),
			ch("up", "A", "S", Captions, 40),
			ch("voice", "A", "S", Voice, 50),
			ch("down", "S", "B", Captions, 40),
		},
		Models: []Model{m("A"), m("B"), remote},
	}
}

func TestJointChoice(t *testing.T) {
	d, n := conversation()
	samples := Samples{}
	want := func(input string, first, final int, steps ...string) Path {
		t.Helper()
		decision, err := n.Plan(d, samples)
		if input == "" {
			if !errors.Is(err, ErrNoRoute) {
				t.Fatal("unauthorized route", decision)
			}
			return Path{}
		}
		if err != nil {
			t.Fatal(err)
		}
		got := decision.Paths[decision.Index]
		var sequence []string
		for _, step := range got.Steps {
			switch s := step.(type) {
			case Hop:
				sequence = append(sequence, s.ID)
			case Model:
				sequence = append(sequence, s.Name)
			}
		}
		if got.Input.ID != input || !slices.Equal(sequence, steps) || got.Timing.First.Duration != measured(first).Duration || got.Timing.Final.Duration != measured(final).Duration {
			t.Fatalf("want %v %v got %v %+v", input, steps, got.Path, got.Timing)
		}
		return got.Path
	}
	want("a1", 130, 210, "voice", "live", "down")
	n.Models[2].Authorized = false
	want("a1", 160, 230, "own", "peer")
	n.Channels[0].Allowed = 0
	// 耗时相同，优先用 B 已取得的信息。
	local := want("received", 170, 240, "own")
	n.Inputs[0].Elapsed = sample(200, 200)
	want("a1", 170, 240, "own", "up", "down")
	samples[local.ID()] = sample(110, 190)
	if !samples.Valid() {
		t.Fatal(samples)
	}
	want("received", 110, 190, "own")
	n.Inputs[0].Source.Track = "other"
	want("a1", 170, 240, "own", "up", "down")
	n.Inputs = []Input{{ID: "ready", At: "A", Source: d.Source, Info: d.Want, Elapsed: sample(90, 160)}}
	n.Models[0].Available = false
	want("ready", 170, 240, "up", "down")
	n.Channels[1].Allowed = 0
	want("", 0, 0)
}

func TestParallelChannelsAndModels(t *testing.T) {
	d, n := conversation()
	initial, err := n.Candidates(d)
	if err != nil || len(initial) != 4 {
		t.Fatal(err, initial)
	}
	other := n.Channels[0]
	other.ID = "another"
	other.Delay = measured(10)
	n.Channels = append(n.Channels, other)
	p, err := n.Plan(d, nil)
	if err != nil || len(p.Paths) != 5 || p.Paths[p.Index].Steps[1].(Hop).ID != "another" {
		t.Fatal(p, err)
	}
	alt := n.Models[0]
	alt.Name = "other-model"
	alt.Elapsed = sample(30, 90)
	n.Models = append(n.Models, alt)
	p, err = n.Plan(d, nil)
	if err != nil || len(p.Paths) != 8 {
		t.Fatal(p, err)
	}
	chosen := p.Paths[p.Index]
	if chosen.Steps[0].(Model).Name != alt.Name || chosen.Steps[1].(Hop).ID != "another" {
		t.Fatal(chosen)
	}
	ids := Samples{}
	for _, path := range p.Paths {
		ids[path.ID()] = sample(199, 300)
	}
	if len(ids) != len(p.Paths) || !ids.Valid() {
		t.Fatal("parallel paths share key")
	}
	ids[chosen.ID()] = sample(300, 500)
	// 变更声明顺序或传输估算后，计时仍只影响原来的通道与模型。
	slices.Reverse(n.Channels)
	n.Channels[0].Delay = measured(0)
	q, err := n.Plan(d, ids)
	if err != nil || q.Paths[q.Index].ID() == chosen.ID() {
		t.Fatal(q, err)
	}
	for _, path := range q.Paths {
		if path.Timing != ids[path.ID()] {
			t.Fatal(path)
		}
	}
}

func TestPathIdentity(t *testing.T) {
	d, n := conversation()
	plan, _ := n.Plan(d, nil)
	p := plan.Paths[plan.Index].Path
	id := p.ID()
	for _, tc := range []struct {
		name   string
		same   bool
		change func(*Path)
	}{
		{"new sentence", true, func(p *Path) { p.Input.Source.Utterance = "2" }},
		{"new delay", true, func(p *Path) { changeHop(*p, 0, func(h *Hop) { h.Delay = measured(300) }) }},
		{"new timing", true, func(p *Path) { changeModel(*p, 1, func(m *Model) { m.Elapsed = sample(3, 4); m.AtLimit = true }) }},
		{"another session", false, func(p *Path) { p.Input.Source.Session = "other" }},
		{"another stream", false, func(p *Path) { p.Input.Source.Track = "other" }},
		{"another speaker", false, func(p *Path) { p.Input.Source.Speaker = "other" }},
		{"another input", false, func(p *Path) { p.Input.ID = "other" }},
		{"another channel", false, func(p *Path) { changeHop(*p, 0, func(h *Hop) { h.ID = "other" }) }},
		{"another direction", false, func(p *Path) { changeHop(*p, 2, func(h *Hop) { h.From, h.To = h.To, h.From }) }},
		{"another model", false, func(p *Path) { changeModel(*p, 1, func(m *Model) { m.Name = "other" }) }},
		{"another payment", false, func(p *Path) { changeModel(*p, 1, func(m *Model) { m.Payment = Delegated }) }},
		{"another language", false, func(p *Path) { changeModel(*p, 1, func(m *Model) { m.Output.Language = "de" }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := Path{Input: p.Input, Steps: slices.Clone(p.Steps)}
			tc.change(&q)
			if (q.ID() == id) != tc.same {
				t.Fatal(q, id, q.ID())
			}
		})
	}
}

func TestSourceIdentityAcrossChannels(t *testing.T) {
	s := Source{Session: "match", Origin: "A", Track: "mic", Speaker: "known"}
	if s.SameUtterance(s) {
		t.Fatal("track is not a sentence")
	}
	s.Utterance = "17"
	if !s.SameUtterance(s) {
		t.Fatal("lost known utterance")
	}
	d, n := conversation()
	d.Source = s
	n.Inputs = n.Inputs[:1]
	n.Inputs[0].Source = s
	if _, err := n.Plan(d, nil); err != nil {
		t.Fatal(err)
	}
	for _, different := range []Source{
		{Session: "match", Origin: "A", Track: "mic", Speaker: "other", Utterance: "17"},
		{Session: "match", Origin: "A", Track: "mic", Speaker: "known", Utterance: "18"},
		{Session: "match", Origin: "A", Track: "mic", Speaker: "known"},
	} {
		if s.SameUtterance(different) {
			t.Fatal("associated unrelated audio")
		}
		n.Inputs[0].Source = different
		if _, err := n.Plan(d, nil); err == nil {
			t.Fatal("matched wrong audio")
		}
	}
}

func TestInformationAndDirection(t *testing.T) {
	d, n := conversation()
	// 同一个选路器也能表达图片在本地提取文字、只传文字，再在接收方翻译。
	picture := Info{Kind: Image}
	text := Info{Kind: Text, Language: "zh"}
	n.Inputs = []Input{Original(d.Source, picture)}
	n.Models = n.Models[:2]
	n.Models[0].Input, n.Models[0].Output = picture, text
	n.Models[1].Input = text
	n.Channels = []Hop{
		{ID: "one", From: "A", To: "C", Supports: Text, Allowed: Text, Delay: measured(5)},
		{ID: "cycle", From: "C", To: "A", Supports: Text, Allowed: Text, Delay: measured(5)},
		{ID: "two", From: "C", To: "D", Supports: Text, Allowed: Text, Delay: measured(5)},
		{ID: "three", From: "D", To: "B", Supports: Text, Allowed: Text, Delay: measured(5)},
	}
	p, err := n.Plan(d, nil)
	if err != nil || len(p.Paths) != 1 || len(p.Paths[0].Steps) != 5 || p.Paths[0].Timing.First.Duration != measured(195).Duration {
		t.Fatal(err, p)
	}
	n.Models[1].Input.Language = "es"
	if _, err := n.Plan(d, nil); !errors.Is(err, ErrNoRoute) {
		t.Fatal(err)
	}
	n.Models[1].Input = text
	n.Channels[2].From, n.Channels[2].To = "D", "C"
	if _, err := n.Plan(d, nil); !errors.Is(err, ErrNoRoute) {
		t.Fatal(err)
	}
}

func TestAmbiguityAndBoundedEnumeration(t *testing.T) {
	d, n := conversation()
	for _, c := range []Network{
		{Inputs: append(n.Inputs, n.Inputs[0])},
		{Channels: append(n.Channels, n.Channels[0])},
		{Models: append(n.Models, n.Models[0])},
	} {
		if _, err := c.Plan(d, nil); !errors.Is(err, ErrAmbiguous) {
			t.Fatal(err)
		}
	}
	n.Inputs = n.Inputs[1:]
	n.Channels = nil
	from := "A"
	for i := 0; i < 16; i++ {
		to := fmt.Sprint(i)
		for _, id := range []string{"x", "y"} {
			n.Channels = append(n.Channels, Hop{ID: id, From: from, To: to, Supports: Voice, Allowed: Voice})
		}
		from = to
	}
	if p, err := n.Plan(d, nil); !errors.Is(err, ErrTooComplex) || p.Index != -1 || len(p.Paths) > 0 {
		t.Fatal(err, p)
	}
}

func TestSeveralServicesAndIndependentProcessing(t *testing.T) {
	d, n := conversation()
	n.Inputs = n.Inputs[1:]
	n.Models = n.Models[2:]
	n.Channels = n.Channels[2:]
	closer := n.Models[0]
	closer.At = "S2"
	closer.Elapsed = sample(15, 35)
	n.Models = append(n.Models, closer)
	n.Channels = append(n.Channels,
		Hop{ID: "voice", From: "A", To: "S2", Supports: Voice, Allowed: Voice, Delay: measured(20)},
		Hop{ID: "another-downlink", From: "S2", To: "B", Supports: Captions, Allowed: Captions, Delay: measured(20)})
	plan, err := n.Plan(d, nil)
	if err != nil || len(plan.Paths) != 2 || plan.Paths[plan.Index].Steps[1].(Model).At != "S2" {
		t.Fatal(plan, err)
	}
	fast := plan.Paths[plan.Index].ID()
	n.Channels[2].Allowed = 0
	plan, err = n.Plan(d, Samples{fast: sample(1, 2)})
	if err != nil || plan.Paths[plan.Index].Steps[1].(Model).At != "S" || plan.Paths[plan.Index].ID() == fast {
		t.Fatal(plan, err)
	}

	// 不同的上行可以独立授权同一模型。另加不限制入站通道的同名声明会产生歧义。
	wildcard := n.Models[0]
	wildcard.Via = ""
	for _, at := range []int{0, len(n.Models)} {
		q := n
		q.Models = slices.Insert(slices.Clone(n.Models), at, wildcard)
		if _, err := q.Plan(d, nil); !errors.Is(err, ErrAmbiguous) {
			t.Fatal(err)
		}
	}
}
