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
