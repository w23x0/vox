package caption

import (
	"testing"

	"github.com/w23x0/Vox/contract"
)

func feed(s *Segmenter, deltas ...string) []contract.Caption {
	var out []contract.Caption
	for _, d := range deltas {
		out = append(out, s.Append(d)...)
	}
	return out
}

func finals(cs []contract.Caption) []string {
	var f []string
	for _, c := range cs {
		if c.Final {
			f = append(f, c.ID+":"+c.Text)
		}
	}
	return f
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestSplitEnglish(t *testing.T) {
	// OpenAI 翻译文档的增量风格：以空格开头的追加片段。
	s := New(contract.CaptionTarget, "t", true)
	out := feed(s, " I can", " hear you.", " It costs 3.5", " dollars, cheap!", " Bye")
	eq(t, finals(out), []string{"t-1:I can hear you.", "t-2:It costs 3.5 dollars, cheap!"})
	last := out[len(out)-1]
	if last.Final || last.ID != "t-3" || last.Text != "Bye" {
		t.Fatalf("in-progress = %+v", last)
	}
	eq(t, finals(s.Break()), []string{"t-3:Bye"})
	if s.Break() != nil {
		t.Fatal("second Break should be empty")
	}
}

func TestSplitCJK(t *testing.T) {
	s := New(contract.CaptionSource, "s", true)
	out := feed(s, "你好。", "「真的吗？」他问", "。好")
	eq(t, finals(out), []string{"s-1:你好。", "s-2:「真的吗？」", "s-3:他问。"})
	// 句末标点停在增量末尾：要等下一个字符才知道收没收（收尾引号要跟着走）。
	s = New(contract.CaptionSource, "s", true)
	if f := finals(feed(s, "完了。")); len(f) != 0 {
		t.Fatalf("premature final %q", f)
	}
	eq(t, finals(s.Break()), []string{"s-1:完了。"})
}

func TestNoSplit(t *testing.T) {
	s := New(contract.CaptionTarget, "a", false)
	s.Ref = func() string { return "q-1" }
	out := feed(s, "One. ", "Two.")
	if len(finals(out)) != 0 {
		t.Fatalf("split=false must not split: %+v", out)
	}
	if out[len(out)-1].Text != "One. Two." || out[0].Ref != "q-1" {
		t.Fatalf("snapshot %+v", out)
	}
	eq(t, finals(s.Replace(" One. Two! ")), []string{"a-1:One. Two!"})
	if s.ID() != "a-2" || s.Active() {
		t.Fatal("state after Replace")
	}
}
