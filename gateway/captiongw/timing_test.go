package captiongw

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/routing"
)

func TestModelTimeScopeAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var translator Translator
		tr := Translation{Route: Route{Language: "en"}, Profile: "live", Payment: routing.Service}
		observed := routing.Timing{First: routing.Delay{Basis: routing.Measured, Duration: 20 * time.Millisecond}}
		translator.observe(tr, observed)
		for _, other := range []Translation{
			{Route: Route{Language: "es"}, Profile: tr.Profile, Payment: tr.Payment},
			{Route: tr.Route, Profile: "different", Payment: tr.Payment},
			{Route: tr.Route, Profile: tr.Profile, Payment: routing.Delegated},
		} {
			if got := translator.timing(other); got != (routing.Timing{}) {
				t.Fatal("unrelated timing", got)
			}
		}
		if got := translator.timing(tr); got != observed {
			t.Fatal(got)
		}
		time.Sleep(modelSampleAge + time.Second)
		if got := translator.timing(tr); got != (routing.Timing{}) {
			t.Fatal("expired sample", got)
		}
	})
}

func TestVoteBindsUtteranceAndSteps(t *testing.T) {
	source := routing.Source{Origin: "a", Session: "game", Track: "mic", Utterance: "one"}
	p := routing.Path{Input: routing.Original(source, routing.Info{Kind: routing.Voice})}
	proposal := Proposal{Offer: Offer{Input: p.Input}}
	first := vote(proposal, p)
	next := p
	next.Input.Source.Utterance = "two"
	if next.ID() != p.ID() || vote(proposal, next) == first {
		t.Fatal("reused approval with the timing sample")
	}
	proposal.Offer.Input.Source.Utterance = "two"
	if vote(proposal, p) == first {
		t.Fatal("did not bind public source")
	}
	proposal.Offer.Input = p.Input
	p.Steps = []routing.Step{routing.Hop{From: "a", To: "b", ID: "other"}}
	if vote(proposal, p) == first {
		t.Fatal("did not bind selected channel")
	}
}
