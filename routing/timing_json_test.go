package routing

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDelayJSONRejectsIncompleteReports(t *testing.T) {
	for _, tc := range []struct {
		raw string
		dst any
	}{
		{`{"elapsed":{"First":{"Basis":"measured"}}}`, new(LocalCandidates)},
		{`{"options":[{"elapsed":{"Final":{"Basis":"estimated","Duration":null}}}]}`, new(LocalCandidates)},
		{`{"Elapsed":{"First":{"Duration":null,"Basis":"measured"}}}`, new(Input)},
		{`{"Elapsed":{"Final":{"Basis":"estimated"}}}`, new(Model)},
		{`{"Delay":{"Basis":"estimated"}}`, new(Hop)},
		{`{"Delay":{"Basis":"measured","Duration":0,"unexpected":1}}`, new(Hop)},
	} {
		dec := json.NewDecoder(strings.NewReader(tc.raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(tc.dst); err == nil {
			t.Errorf("%T 接受了无效耗时 %s", tc.dst, tc.raw)
		}
	}
}

func TestTimingJSONRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want Timing
	}{
		{`{}`, Timing{}},
		{`{"First":{},"Final":{"Duration":null}}`, Timing{}},
		{`{"First":{"Duration":0},"Final":{"Basis":""}}`, Timing{}},
		{`{"First":{"Duration":0,"Basis":"measured"},"Final":{"Basis":"estimated","Duration":0}}`,
			Timing{First: Delay{Basis: Measured}, Final: Delay{Basis: Estimated}}},
		{`{"First":{"Duration":35000000,"Basis":"estimated"}}`,
			Timing{First: Delay{Duration: 35 * time.Millisecond, Basis: Estimated}}},
	} {
		var got Timing
		if err := json.Unmarshal([]byte(tc.raw), &got); err != nil || !got.Valid() || got != tc.want {
			t.Errorf("解码 %s 得到 %v，期望 %v，错误 %v", tc.raw, got, tc.want, err)
			continue
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var roundTrip Timing
		if err := json.Unmarshal(b, &roundTrip); err != nil || roundTrip != tc.want {
			t.Errorf("往返传输 %s 得到 %v，期望 %v，错误 %v", b, roundTrip, tc.want, err)
		}
	}
}
