package routing

import (
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

func TestCaptionTiming(t *testing.T) {
	var clock CaptionTiming
	for i, step := range []struct {
		id, text       string
		at             time.Duration
		final, changed bool
	}{
		{"bad", "　", 1, false, false},
		{" ", "无编号", 2, false, false},
		{"early", "过早", -1, false, false},
		{"a", "首", 3, false, true},
		{"b", "别句", 4, true, false},
		{"a", "更新", 5, false, false},
		{"a", "回退", 2, true, false},
		{"a", "定稿", 6, true, true},
		{"a", "重复", 7, true, false},
	} {
		c := contract.Caption{ID: step.id, Text: step.text, Final: step.final, Role: contract.CaptionTarget}
		if clock.Observe(c, step.at) != step.changed {
			t.Fatalf("step %d: %+v", i, clock)
		}
	}
	if got := clock.Timing(); got != (Timing{First: Delay{3, Measured}, Final: Delay{6, Measured}}) {
		t.Fatal(got)
	}
}
