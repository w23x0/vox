package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// captionsOnly 是测试用的 driver：声明实时翻译和 PCM16 输入，但不出音频（只出字幕的模型）。不模拟任何厂商。
type captionsOnly struct{}

func (captionsOnly) Open(json.RawMessage) (contract.Model, error) { return captionsOnly{}, nil }
func (captionsOnly) Run(ctx context.Context, _ contract.Call) error {
	<-ctx.Done()
	return ctx.Err()
}
func (captionsOnly) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex},
		AudioIn:       &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1},
		LiveTranslate: &contract.LiveTranslate{AutoSource: true}}
}

func init() { contract.Register("pipeline-test-captions-only", captionsOnly{}) }

// 不出译音的模型照样列出来、可用，只是标明 AudioOut=false；开着译音时 Pick 不选它，只开字幕时可以选。
func TestPickByOutputs(t *testing.T) {
	eng := engine.New(nil)
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: map[string]engine.Profile{"text": {Driver: "pipeline-test-captions-only"}}})
	if err != nil {
		t.Fatal(err)
	}
	var text Model
	for _, m := range Models(ten, nil) {
		if m.Name == "text" {
			text = m
		}
	}
	if text.Name == "" || text.Unavailable != "" || text.AudioOut {
		t.Fatalf("只出字幕的模型：%+v", text)
	}
	if _, err := Pick(Models(ten, nil), "", "", "zh", false, LanguageName); err != nil {
		t.Fatalf("只开字幕时应能选它：%v", err)
	}
	if _, err := Pick(Models(ten, nil), "", "", "zh", true, LanguageName); err == nil || !strings.Contains(err.Error(), "不出译音") {
		t.Fatalf("开着译音时应说明能翻的模型都不出译音，实际 %v", err)
	}
	if _, err := Pick(Models(ten, nil), "text", "", "zh", true, LanguageName); err == nil || !strings.Contains(err.Error(), "不出译音") {
		t.Fatalf("指定了不出译音的模型又开着译音应报错，实际 %v", err)
	}

	// 自动选择时，开着译音就跳过不出译音的、选后面出译音的。
	lt := &contract.LiveTranslate{AutoSource: true}
	ms := []Model{{Name: "a", Translate: lt}, {Name: "b", Translate: lt, AudioOut: true}}
	if m, err := Pick(ms, "", "", "zh", true, LanguageName); err != nil || m.Name != "b" {
		t.Fatalf("开着译音应选 b，实际 %s %v", m.Name, err)
	}
	if m, err := Pick(ms, "", "", "zh", false, LanguageName); err != nil || m.Name != "a" {
		t.Fatalf("只开字幕应选排在前面的 a，实际 %s %v", m.Name, err)
	}

	// specOf：输入总要 PCM16，输出只在开着译音时要求。
	if _, err := specOf(ten, "text", false); err != nil {
		t.Fatalf("只开字幕不该要求音频输出：%v", err)
	}
	if _, err := specOf(ten, "text", true); err == nil {
		t.Fatal("开着译音时应要求音频输出")
	}
}

// 一个输出都没开：在碰音频设备之前就报错。
func TestStartNeedsAnOutput(t *testing.T) {
	_, err := Start(nil, nil, nil, Config{Kind: Listen, Program: "x", Target: "zh"}, Callbacks{})
	if !errors.Is(err, ErrNoOutput) {
		t.Fatalf("err = %v, want ErrNoOutput", err)
	}
}
