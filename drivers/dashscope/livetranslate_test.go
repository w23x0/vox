package dashscope

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/w23x0/Vox/contract"
)

// 只出文本：session.update 的模态字段对照百炼文档「实时音视频翻译」2026-12 版的示例
// （3.5：configure_session 里 "modalities": ["text"]；3.8：update_session(output_modalities=["text"])）。
// 仅对照文档，未真测。
func TestLiveSessionUpdateTextOnly(t *testing.T) {
	v38 := &liveModel{cfg: config{Model: "qwen3.8-livetranslate-flash-realtime"}, v38: true}
	v35 := &liveModel{cfg: config{Model: "qwen3.5-livetranslate-flash-realtime"}}
	cases := []struct {
		m        *liveModel
		modality string
		field    string
		want     string
	}{
		{v38, "", "output_modalities", `["text","audio"]`},
		{v38, "audio", "output_modalities", `["text","audio"]`},
		{v38, "text", "output_modalities", `["text"]`},
		{v35, "", "modalities", `["text","audio"]`},
		{v35, "text", "modalities", `["text"]`},
	}
	for _, c := range cases {
		s := c.m.sessionUpdate(liveParams{Target: "el", Modality: c.modality})
		got, _ := json.Marshal(s[c.field])
		if string(got) != c.want {
			t.Errorf("%s modality=%q: %s = %s, want %s", c.m.cfg.Model, c.modality, c.field, got, c.want)
		}
		if tr, _ := json.Marshal(s["translation"]); string(tr) != `{"language":"el"}` {
			t.Errorf("translation = %s", tr)
		}
	}
}

// 参数不对在建连之前就报错。
func TestLiveModalityBadInput(t *testing.T) {
	m := &liveModel{cfg: config{Model: "qwen3.5-livetranslate-flash-realtime"}}
	for _, params := range []string{`{"modality":"video"}`, `{"modality":"text","voice":"Tina"}`} {
		err := m.Run(context.Background(), contract.Call{Mode: contract.Duplex, Params: json.RawMessage(params)})
		if !errors.Is(err, contract.ErrBadInput) {
			t.Errorf("%s: err = %v, want ErrBadInput", params, err)
		}
	}
}

// 能力声明：两代都能只出文本，只出文本时多 31 种目标语种；3.5 能指定整张表里的源语种。
func TestLiveSpecTextOnly(t *testing.T) {
	for _, model := range []string{"qwen3.8-livetranslate-flash-realtime", "qwen3.5-livetranslate-flash-realtime"} {
		m, err := newLiveModel(config{Model: model}, "k")
		if err != nil {
			t.Fatal(err)
		}
		lt := m.(*liveModel).Spec().LiveTranslate
		if !lt.TextOnly || len(lt.Targets) != 29 || len(lt.TextTargets) != 60 {
			t.Errorf("%s: TextOnly=%v Targets=%d TextTargets=%d", model, lt.TextOnly, len(lt.Targets), len(lt.TextTargets))
		}
		if lt.CanTarget("el", false) || !lt.CanTarget("el", true) || !lt.CanTarget("zh", true) {
			t.Errorf("%s: 希腊语只能只出文本", model)
		}
	}
	m, _ := newLiveModel(config{Model: "qwen3.5-livetranslate-flash-realtime"}, "k")
	if lt := m.(*liveModel).Spec().LiveTranslate; !lt.CanSource("uk") || !lt.CanSource("yue") {
		t.Error("3.5 能指定语种表里的任意源语种")
	}
}
