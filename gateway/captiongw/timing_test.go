package captiongw

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

func TestModelTimeScopeAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var translator Translator
		tr := Translation{Route: Route{Language: "en"}, Profile: "live", Payment: routing.Service}
		observed := routing.Timing{First: routing.Delay{Basis: routing.Measured, Duration: 20 * time.Millisecond}}
		translator.observe(tr, nil, time.Now(), observed)
		for _, other := range []Translation{
			{Route: Route{Language: "es"}, Profile: tr.Profile, Payment: tr.Payment},
			{Route: tr.Route, Profile: "different", Payment: tr.Payment},
			{Route: tr.Route, Profile: tr.Profile, Payment: routing.Delegated},
		} {
			if got := translator.latencies[other.timingKey()].Current(); got != (routing.Timing{}) {
				t.Fatal("unrelated timing", got)
			}
		}
		if got := translator.latencies[tr.timingKey()].Current(); got != observed {
			t.Fatal(got)
		}
		time.Sleep(timing.Age + time.Second)
		if got := translator.latencies[tr.timingKey()].Current(); got != (routing.Timing{}) {
			t.Fatal("expired sample", got)
		}
	})
}
