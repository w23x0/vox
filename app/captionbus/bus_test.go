package captionbus

import (
	"encoding/json"
	"testing"

	"github.com/w23x0/Vox/app/captionfeed"
)

func snap(stream, id, text string, final bool) captionfeed.Snapshot {
	return captionfeed.Snapshot{Stream: stream, ID: id, Role: "target", Text: text, Final: final}
}

// drain 取出缓冲里现有的全部消息。
func drain(s *Sub) []Message {
	var out []Message
	for {
		select {
		case m := <-s.C():
			out = append(out, m)
		default:
			return out
		}
	}
}

func TestInitialStateOnlyOpenSentences(t *testing.T) {
	b := New()
	b.SetDisplay(Display{Style: json.RawMessage(`{"version":2}`), Hidden: []string{"speak"}})
	b.Publish(snap("listen", "a", "说完了", true))
	b.Publish(snap("listen", "b", "还在", false))
	b.Publish(snap("speak", "c", "still", false))
	b.Publish(snap("listen", "b", "还在说", false))

	sub := b.Subscribe("", []string{"listen"}, 0)
	defer sub.Close()
	ms := drain(sub)
	if len(ms) != 2 || ms[0].Display == nil || string(ms[0].Display.Style) != `{"version":2}` || ms[0].Display.Hidden[0] != "speak" {
		t.Fatalf("first message should be display: %+v", ms)
	}
	if c := ms[1].Caption; c == nil || c.ID != "b" || c.Text != "还在说" {
		t.Fatalf("want latest open sentence b, got %+v", ms[1])
	}

	// 实时：只收订阅的路；定稿后不再补发。
	b.Publish(snap("speak", "c", "still talking", false))
	b.Publish(snap("listen", "b", "还在说话", true))
	ms = drain(sub)
	if len(ms) != 1 || ms[0].Caption.Final != true {
		t.Fatalf("live: %+v", ms)
	}
	again := b.Subscribe("", nil, 0)
	defer again.Close()
	ms = drain(again)
	if len(ms) != 2 || ms[1].Caption.Stream != "speak" {
		t.Fatalf("after final only speak/c should be open: %+v", ms)
	}
}

func TestTimestampsAndSpeaker(t *testing.T) {
	b := New()
	s := snap("discord", "x", "hi", false)
	s.Speaker = "Alice"
	s.T = 999999 // 发的一方给的 t 不算数
	got := b.Publish(s)
	if got.T >= 999999 || got.Speaker != "Alice" {
		t.Fatalf("%+v", got)
	}
}

func TestSlowSubscriberDropped(t *testing.T) {
	b := New()
	changes := 0
	b.OnChange(func() { changes++ })
	sub := b.Subscribe("slow", nil, 0)
	if len(b.Subscribers()) != 1 || changes != 1 {
		t.Fatalf("subscribers %+v changes %d", b.Subscribers(), changes)
	}
	for i := range 200 {
		b.Publish(snap("listen", string(rune('a'+i%26)), "x", true))
	}
	select {
	case <-sub.Done():
	default:
		t.Fatal("slow subscriber not dropped")
	}
	if len(b.Subscribers()) != 0 || changes != 2 {
		t.Fatalf("subscribers %+v changes %d", b.Subscribers(), changes)
	}
	sub.Close() // 幂等
	if changes != 2 {
		t.Fatal("double close counted")
	}
}

func TestKeepOpenBounded(t *testing.T) {
	b := New()
	for i := range KeepOpen + 10 {
		b.Publish(captionfeed.Snapshot{Stream: "listen", ID: string(rune(0x4e00 + i)), Role: "source", Text: "x"})
	}
	sub := b.Subscribe("", nil, 0)
	defer sub.Close()
	if n := len(drain(sub)); n != KeepOpen+1 {
		t.Fatalf("got %d initial messages", n)
	}
}
