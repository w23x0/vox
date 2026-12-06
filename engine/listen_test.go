package engine

import (
	"testing"
	"time"
)

// 选路只算这条流的听众报来的往返：撤销了的、别的流的听众不影响选谁。
func TestOnlyListeners(t *testing.T) {
	st := CandidateStats{ListenerRTT: map[string]time.Duration{"b": 10 * time.Millisecond, "gone": time.Second}}
	if got := onlyListeners(st, nil); len(got.ListenerRTT) != 2 {
		t.Fatalf("nil filter changed stats: %v", got.ListenerRTT)
	}
	got := onlyListeners(st, []string{"b", "never-reported"})
	if len(got.ListenerRTT) != 1 || got.ListenerRTT["b"] != 10*time.Millisecond {
		t.Fatalf("filtered %v", got.ListenerRTT)
	}
	if len(st.ListenerRTT) != 2 {
		t.Fatal("filter modified the original map")
	}
	if got := onlyListeners(st, []string{}); len(got.ListenerRTT) != 0 {
		t.Fatalf("empty list kept %v", got.ListenerRTT)
	}
}
