package plugin

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/w23x0/Vox/routing"
)

func TestLocalOnlyMessage(t *testing.T) {
	var m Message
	if err := Decode([]byte(`{"op":"subscribe","localOnly":true}`), &m); err != nil || !m.LocalOnly {
		t.Fatal(m, err)
	}
	for _, local := range []bool{true, false} {
		m.LocalOnly = local
		b, err := json.Marshal(m)
		if err != nil || bytes.Contains(b, []byte(`"localOnly"`)) != local {
			t.Fatal(string(b), err)
		}
	}
}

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
