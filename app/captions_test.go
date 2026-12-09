package main

import (
	"encoding/json"
	"testing"

	"github.com/w23x0/Vox/app/captionstyle"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
)

// 外壳内部也走字幕总线：悬浮字幕的设置变成所有出口共用的显示设置，流水线的字幕发进总线。
func TestCaptionsGoThroughBus(t *testing.T) {
	s := &VoxService{}
	s.setDisplay(OverlayConfig{Style: captionstyle.Default()})
	sub := s.captions().bus.Subscribe("", nil, 0)
	defer sub.Close()
	d := (<-sub.C()).Display
	var st captionstyle.Style
	if err := json.Unmarshal(d.Style, &st); err != nil || st.Version != captionstyle.Version || len(d.Hidden) != 1 || d.Hidden[0] != "speak" {
		t.Fatalf("display %+v (%v)", d, err)
	}
	s.setDisplay(OverlayConfig{Style: captionstyle.Default(), IncludeSpeak: true})
	if d := (<-sub.C()).Display; len(d.Hidden) != 0 {
		t.Fatalf("includeSpeak still hides: %+v", d.Hidden)
	}
	s.publishCaption(pipeline.Speak, contract.Caption{Role: contract.CaptionTarget, ID: "1", Text: "hi", Final: true})
	if c := (<-sub.C()).Caption; c.Stream != "speak" || c.Text != "hi" || !c.Final {
		t.Fatalf("caption %+v", c)
	}
	if got := s.PluginLinks(); got.Inputs == nil || len(got.Outputs) != 0 {
		t.Fatalf("links %+v", got)
	}
}
