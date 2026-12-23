package plugin

import (
	"testing"

	"github.com/w23x0/Vox/routing"
)

func TestPortFormats(t *testing.T) {
	for _, k := range []routing.Content{routing.Text, routing.Captions, routing.Image, routing.Voice} {
		if Kind(KindName(k)) != k {
			t.Fatal(k)
		}
	}
	if KindName(routing.Control) != "" || KindName(routing.Voice|routing.Text) != "" {
		t.Fatal("端口类型必须唯一且可传送")
	}
	for _, tc := range []struct {
		kind string
		rate int
		ok   bool
	}{
		{"voice", 0, true}, {"voice", 8000, true}, {"voice", 192000, true}, {"voice", 7999, false}, {"voice", 192001, false}, {"image", 0, true}, {"text", 16000, false},
	} {
		p := Port{ID: "sound", Name: "声音", Kind: tc.kind, Rate: tc.rate}
		m := Manifest{Version: Version, ID: "p", Name: "插件", Entry: "main", Inputs: []Port{p}}
		if (m.Validate() == nil) != tc.ok {
			t.Fatal("输入", tc)
		}
		m.Inputs = nil
		p.Scope = Private
		m.Outputs = []Port{p}
		if (m.Validate() == nil) != tc.ok {
			t.Fatal("输出", tc)
		}
	}
}

func TestModelSetting(t *testing.T) {
	m := Manifest{Version: Version, ID: "x", Name: "测试", Views: []View{{ID: "v", Name: "页", HTML: "v.html"}}}
	check := func(s Setting, ok bool) {
		t.Helper()
		m.Settings = []Setting{s}
		if err := m.Validate(); (err == nil) != ok {
			t.Fatalf("%+v：%v", s, err)
		}
	}
	s := Setting{ID: "model", Label: "模型", Kind: "model", Models: []string{"a", "b"}}
	check(s, true)
	if s.Initial() != "a" || !s.Accepts("b") || s.Accepts("c") || s.Accepts("") {
		t.Fatal("只能从列出的模型里选，缺省是第一个")
	}
	check(Setting{ID: "model", Label: "模型", Kind: "model"}, false)
	check(Setting{ID: "model", Label: "模型", Kind: "model", Models: []string{"a", "a"}}, false)
	check(Setting{ID: "model", Label: "模型", Kind: "model", Models: []string{"a"}, Default: "b"}, false)
	check(Setting{ID: "t", Label: "文字", Models: []string{"a"}}, false)
	check(Setting{ID: "t", Label: "文字", Kind: "toggle"}, false)
}

// 送到屏幕只对自己看的字幕成立。写错了要说，不能当成普通输出默默忽略。
func TestScreenPort(t *testing.T) {
	good := Port{ID: "c", Name: "屏幕", Kind: "captions", Scope: Local, To: Screen}
	valid := func(in bool, change func(*Port)) bool {
		p := good
		change(&p)
		m := Manifest{Version: Version, ID: "p", Name: "插件", Entry: "main"}
		if in {
			m.Inputs = []Port{p}
		} else {
			m.Outputs = []Port{p}
		}
		return m.Validate() == nil
	}
	if !valid(false, func(*Port) {}) {
		t.Fatal("正确的写法被拒绝")
	}
	if valid(true, func(p *Port) { p.Scope = "" }) || valid(false, func(p *Port) { p.Scope = Public }) ||
		valid(false, func(p *Port) { p.Kind = "voice" }) || valid(false, func(p *Port) { p.To = "tv" }) {
		t.Fatal("接受了无效的去向")
	}
}
