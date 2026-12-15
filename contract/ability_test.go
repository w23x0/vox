package contract

import "testing"

func TestSpecCloneKeepsDriverLanguageListsPrivate(t *testing.T) {
	spec := Spec{
		LiveTranslate: &LiveTranslate{Targets: []string{"zh"}, Sources: []string{"en"}, TextTargets: []string{"fr"}, TextOnly: true},
		Transcribe:    &Transcribe{Languages: []string{"de"}},
		AudioOut:      &AudioFormat{Rate: 24000},
	}
	other := spec.Clone()
	other.LiveTranslate.Targets[0] = "it"
	other.LiveTranslate.Sources[0] = "it"
	other.LiveTranslate.TextTargets[0] = "it"
	other.Transcribe.Languages[0] = "it"
	other.AudioOut.Rate = 8000
	tr := spec.LiveTranslate
	if !tr.CanTarget("zh", false) || !tr.CanTarget("fr", true) || !tr.CanSource("en") ||
		!spec.Transcribe.CanLanguage("de") || spec.AudioOut.Rate != 24000 {
		t.Fatal("editing a copy changed the driver capabilities")
	}
}

func TestLiveTranslateCan(t *testing.T) {
	auto := &LiveTranslate{Targets: []string{"zh", "en"}, AutoSource: true}
	fixed := &LiveTranslate{Targets: []string{"zh"}, Sources: []string{"en", "yue"}}
	any := &LiveTranslate{AnySource: true, AutoSource: true}
	var none *LiveTranslate

	for _, c := range []struct {
		name string
		lt   *LiveTranslate
		src  string
		want bool
	}{
		{"auto 能自动", auto, "", true},
		{"auto 写 auto 也算自动", auto, "auto", true},
		{"auto 不能指定", auto, "en", false},
		{"fixed 不能自动", fixed, "", false},
		{"fixed 表里有", fixed, "yue", true},
		{"fixed 表里没有", fixed, "ja", false},
		{"any 任意代码", any, "xx", true},
		{"nil 什么都不能", none, "", false},
	} {
		if got := c.lt.CanSource(c.src); got != c.want {
			t.Errorf("%s: CanSource(%q) = %v", c.name, c.src, got)
		}
	}
	if !auto.CanTarget("en", false) || auto.CanTarget("ja", false) {
		t.Error("有语种表时只认表里的目标语种")
	}
	if !any.CanTarget("ja", false) {
		t.Error("没有语种表时目标语种一律放行（由上游判断）")
	}
	if none.CanTarget("zh", false) || none.CanTarget("zh", true) {
		t.Error("nil 不能翻译")
	}

	// 只出字幕时的语种表：只有声明了 TextOnly 才换表；TextTargets 为空就沿用 Targets。
	text := &LiveTranslate{Targets: []string{"zh"}, TextOnly: true, TextTargets: []string{"zh", "el"}}
	if !text.CanTarget("el", true) || text.CanTarget("el", false) {
		t.Error("只出字幕时用 TextTargets，出译音时用 Targets")
	}
	noText := &LiveTranslate{Targets: []string{"zh"}, TextTargets: []string{"zh", "el"}}
	if noText.CanTarget("el", true) {
		t.Error("没声明 TextOnly 的模型只开字幕也照样出译音，语种按 Targets")
	}
	sameList := &LiveTranslate{Targets: []string{"zh"}, TextOnly: true}
	if !sameList.CanTarget("zh", true) || sameList.CanTarget("el", true) {
		t.Error("TextTargets 为空时只出字幕也按 Targets")
	}
}

func TestTranscribeCanLanguage(t *testing.T) {
	list := &Transcribe{Languages: []string{"zh", "en"}, AutoLanguage: true}
	any := &Transcribe{AnyLanguage: true}
	var none *Transcribe
	for _, c := range []struct {
		name string
		tr   *Transcribe
		lang string
		want bool
	}{
		{"自动", list, "", true},
		{"auto 也算自动", list, "auto", true},
		{"表里有", list, "en", true},
		{"表里没有", list, "ja", false},
		{"任意代码", any, "xx", true},
		{"不能自动", any, "", false},
		{"nil", none, "", false},
	} {
		if got := c.tr.CanLanguage(c.lang); got != c.want {
			t.Errorf("%s: CanLanguage(%q) = %v", c.name, c.lang, got)
		}
	}
}
