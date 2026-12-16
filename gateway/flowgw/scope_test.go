package flowgw

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestVoteBindsUtteranceAndSteps(t *testing.T) {
	source := routing.Source{Origin: "a", Session: "game", Track: "mic", Utterance: "one"}
	p := routing.Path{Input: routing.Original(source, routing.Info{Kind: routing.Voice})}
	proposal := Proposal{Send: Resources{Inputs: []routing.Input{p.Input}}}
	first := digest("one", proposal, p)
	raw, err := json.Marshal(proposal.Request)
	if err != nil || bytes.Contains(raw, []byte("CompareLocal")) {
		t.Fatal("普通请求应保持原来的消息格式", string(raw), err)
	}
	compared := proposal
	compared.Request.CompareLocal = true
	if digest("one", compared, p) == first {
		t.Fatal("改变本机比较范围后不能沿用原来的确认")
	}
	if first == digest("two", proposal, p) {
		t.Fatal("approval reused across requests")
	}
	next := p
	next.Input.Source.Utterance = "two"
	if next.ID() != p.ID() || digest("one", proposal, next) == first {
		t.Fatal("reused approval with the timing sample")
	}
	proposal.Send.Inputs[0].Source.Utterance = "two"
	if digest("one", proposal, p) == first {
		t.Fatal("did not bind public source")
	}
	proposal.Send.Inputs[0] = p.Input
	p.Steps = []routing.Step{routing.Hop{From: "a", To: "b", ID: "other"}}
	if digest("one", proposal, p) == first {
		t.Fatal("did not bind selected channel")
	}
}

func TestScopeBindsRequestAndResponse(t *testing.T) {
	machineID := func() string {
		id, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id.ID()
	}
	a, b, c, server := machineID(), machineID(), machineID(), machineID()
	pair := Scope{"party", a, b}
	if _, err := pair.member(c); err == nil {
		t.Fatal("third member")
	}
	d := routing.Demand{Source: routing.Source{Session: "party", Origin: a}, Receiver: b, Want: routing.Info{Kind: routing.Captions, Language: "en"}}
	req := Request{Demand: d}
	if !req.validRequest(server, pair) || req.validRequest(server, Scope{}) {
		t.Fatal("only a scoped request can omit the track")
	}
	compare := req
	compare.CompareLocal = true
	if compare.validRequest(server, pair) {
		t.Fatal("尚未确定音轨的定向请求不能开启同源比较")
	}
	for _, other := range []Scope{{"party", b, a}, {"party", a, c}, {"party", c, b}, {"other", a, b}} {
		if req.validRequest(server, other) {
			t.Fatal("widened scope", other)
		}
	}
	src := d.Source
	src.Track = "mic"
	in := routing.Original(src, routing.Info{Kind: routing.Voice})
	offer := Resources{Inputs: []routing.Input{in}}
	if got, ok := bindSource(d, offer); !ok || got.Source != src {
		t.Fatal(got)
	}
	for _, change := range []func(*routing.Source){func(s *routing.Source) { s.Session = "other" }, func(s *routing.Source) { s.Origin = c }} {
		other := in
		change(&other.Source)
		if _, ok := bindSource(d, Resources{Inputs: []routing.Input{other}}); ok {
			t.Fatal("foreign source")
		}
		other.At = b
		req.Receive.Inputs = []routing.Input{other}
		if req.validRequest(server, pair) {
			t.Fatal("foreign copy")
		}
	}
	if _, ok := bindSource(d, Resources{Inputs: []routing.Input{in, in}}); ok {
		t.Fatal("ambiguous origin")
	}
}
