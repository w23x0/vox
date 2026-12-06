package contract

import "testing"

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
	if !auto.CanTarget("en") || auto.CanTarget("ja") {
		t.Error("有语种表时只认表里的目标语种")
	}
	if !any.CanTarget("ja") {
		t.Error("没有语种表时目标语种一律放行（由上游判断）")
	}
	if none.CanTarget("zh") {
		t.Error("nil 不能翻译")
	}
}
