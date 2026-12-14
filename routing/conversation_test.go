package routing

import "testing"

func TestJointChoice(t *testing.T) {
	source := Source{Session: "match", Track: "alice", Origin: "A"}
	d := Demand{Source: source, Language: "en", Receiver: "B"}
	m := Local{Available: true, Authorized: true, Elapsed: sample(90, 160)}
	a := Speaker{Model: m, SendVoice: true, SendCaptions: true, Direct: true, DirectDelay: measured(70), TextUplink: measured(40), VoiceUplink: measured(50)}
	b := Listener{GameTrack: source.Track, GameDelay: measured(80), Model: m, Direct: true, Receive: true, Downlink: measured(40)}
	s := ServiceOffer{ID: "S", Receivable: true, Relay: true, RelayAllowed: true, Translate: true, TranslationAllowed: true, Payment: Service, Profile: "live", Elapsed: sample(40, 120)}
	want := func(id string, first, final int) {
		t.Helper()
		decision, err := Choose(d, Candidates(d, a, b, s))
		if id == "" {
			if err == nil {
				t.Fatal("unauthorized route", decision)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		got := decision.Paths[decision.Index]
		if got.ID != id || got.Timing.First.Duration != measured(first).Duration || got.Timing.Final.Duration != measured(final).Duration {
			t.Fatal(id, decision)
		}
	}
	want(Translate, 130, 210)
	s.TranslationAllowed = false
	want(Direct, 160, 230)
	a.Direct = false
	// 游戏与中继耗时相同，优先不额外对外发送。
	want(Game, 170, 240)
	b.GameDelay = measured(200)
	want(Relay, 170, 240)
	b.Observed.Game = sample(110, 190)
	if !b.Observed.Valid() {
		t.Fatal(b.Observed)
	}
	want(Game, 110, 190)
	b.GameTrack = "other"
	want(Relay, 170, 240)
	a.Existing = true
	a.Model.Available = false
	want(Relay, 170, 240)
	s.RelayAllowed = false
	want("", 0, 0)
}
