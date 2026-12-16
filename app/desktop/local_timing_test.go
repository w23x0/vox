package desktop

import (
	"encoding/json"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

func timingTransform() localTransform {
	return localTransform{
		origin: &liveStream{StreamInfo: StreamInfo{Provider: "one", Session: "s", Kind: "voice", Rate: 16000}},
		config: &built{}, variant: "captions", inputRate: 16000,
		model: routing.Model{At: localNode, Name: "live", Payment: routing.Own,
			Input:  routing.Info{Kind: routing.Voice, Language: "en"},
			Output: routing.Info{Kind: routing.Captions, Language: "zh"}},
	}
}

func timingCaption(id, text string, final bool) contract.Frame {
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: id, Text: text, Final: final})
	return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
}

func timingMS(ms int) routing.Delay {
	return routing.Delay{Basis: routing.Measured, Duration: time.Duration(ms) * time.Millisecond}
}

func TestLocalTimingFirstReadableCaption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ts localTimings
		var clock localTiming
		tr := timingTransform()
		ts.observe(tr, &clock, timingCaption("early", "输入前", true))
		time.Sleep(time.Second)
		clock.begin()
		time.Sleep(5 * time.Millisecond)
		clock.begin()
		source := contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption,
			Data: []byte(`{"role":"source","id":"1","text":"hello","final":true}`)}
		for _, f := range []contract.Frame{
			contract.Control(contract.CtlReady, nil), source, contract.Text("文字"),
			{Kind: contract.KindText, Codec: contract.CodecCaption, Data: []byte("{")},
			timingCaption("", "无编号", true), timingCaption(" ", "空编号", false),
			timingCaption("empty", " \t", false),
		} {
			ts.observe(tr, &clock, f)
		}
		if got := ts.estimate(tr); got != (routing.Timing{}) {
			t.Fatal("没有可读译文就产生了耗时", got)
		}
		time.Sleep(15 * time.Millisecond)
		ts.observe(tr, &clock, timingCaption("1", "你", false))
		want := routing.Timing{First: timingMS(20)}
		if got := ts.estimate(tr); got != want {
			t.Fatal("首次可读耗时", got)
		}
		time.Sleep(10 * time.Millisecond)
		for _, f := range []contract.Frame{
			timingCaption("1", "你好", false), timingCaption("2", "另一句", true),
			source, timingCaption("1", "　", true),
		} {
			ts.observe(tr, &clock, f)
		}
		if got := ts.estimate(tr); got != want {
			t.Fatal("预览被重计或定稿串句", got)
		}
		time.Sleep(25 * time.Millisecond)
		ts.observe(tr, &clock, timingCaption("1", "你好！", true))
		want.Final = timingMS(55)
		time.Sleep(time.Second)
		clock.begin()
		ts.observe(tr, &clock, timingCaption("1", "重复", true))
		ts.observe(tr, &clock, timingCaption("2", "下一句", true))
		if got := ts.estimate(tr); got != want {
			t.Fatal("首条与定稿未按同一起点计时", got)
		}
	})
}

func TestLocalTimingOtherFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			kind      routing.Content
			bad, good contract.Frame
		}{
			{routing.Text, contract.Text(" \t\n"), contract.Text("读图")},
			{routing.Text, contract.Text("\xff"), contract.Text("增量")},
			{routing.Voice, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1}},
				contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 0}}},
			{routing.Image, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG},
				contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("png")}},
		} {
			var ts localTimings
			var clock localTiming
			tr := timingTransform()
			tr.model.Output.Kind = tc.kind
			clock.begin()
			ts.observe(tr, &clock, tc.bad)
			ts.observe(tr, &clock, timingCaption("wrong", "不匹配", true))
			time.Sleep(10 * time.Millisecond)
			ts.observe(tr, &clock, tc.good)
			time.Sleep(10 * time.Millisecond)
			ts.observe(tr, &clock, tc.good)
			if got := ts.estimate(tr); got != (routing.Timing{First: timingMS(10)}) {
				t.Fatalf("类型 %v 的首帧耗时或未知定稿有误 %+v", tc.kind, got)
			}
		}
	})
}

func TestLocalTimingScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ts localTimings
		var clock localTiming
		tr := timingTransform()
		clock.begin()
		time.Sleep(30 * time.Millisecond)
		ts.observe(tr, &clock, timingCaption("1", "定稿", true))
		for name, change := range map[string]func(*localTransform){
			"同名来源重开": func(x *localTransform) { x.origin = &liveStream{StreamInfo: tr.origin.StreamInfo} },
			"另一个插件":  func(x *localTransform) { x.origin = &liveStream{StreamInfo: StreamInfo{Provider: "two", Session: "s"}} },
			"无来源":    func(x *localTransform) { x.origin = nil },
			"配置重建":   func(x *localTransform) { x.config = &built{} },
			"模型":     func(x *localTransform) { x.model.Name = "other" },
			"付费":     func(x *localTransform) { x.model.Payment = routing.Service },
			"输入":     func(x *localTransform) { x.model.Input.Kind = routing.Text },
			"输出":     func(x *localTransform) { x.model.Output.Kind = routing.Text },
			"源语种":    func(x *localTransform) { x.model.Input.Language = "" },
			"目标语种":   func(x *localTransform) { x.model.Output.Language = "es" },
			"输入采样率":  func(x *localTransform) { x.inputRate = 24000 },
			"输出采样率":  func(x *localTransform) { x.rate = 24000 },
			"参数":     func(x *localTransform) { x.variant = "captions+playback" },
		} {
			other := tr
			change(&other)
			if got := ts.estimate(other); got != (routing.Timing{}) {
				t.Fatalf("%s 混用样本 %+v", name, got)
			}
		}
		tr.name = "新的显示名"
		if got := ts.estimate(tr); got != (routing.Timing{First: timingMS(30), Final: timingMS(30)}) {
			t.Fatal("直接定稿应同时记首条", got)
		}
		explicit := tr
		explicit.model.Elapsed.First = timingMS(0)
		if got := ts.estimate(explicit); got != explicit.model.Elapsed {
			t.Fatal("没有保留显式实测零，或混入了其它调用的定稿", got)
		}
		tr.origin.closed = true
		if got := ts.estimate(tr); got != (routing.Timing{}) {
			t.Fatal("使用了已关闭来源的样本", got)
		}
	})
}

func TestLocalTimingReplacementAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ts localTimings
		var first, next localTiming
		tr := timingTransform()
		first.begin()
		ts.observe(tr, &first, timingCaption("1", "首条", false))
		selected := tr
		selected.model.Elapsed = ts.estimate(tr)
		if selected.model.Elapsed.First != timingMS(0) {
			t.Fatal("同一时刻的实测零变成未知")
		}
		next.begin()
		time.Sleep(10 * time.Millisecond)
		ts.observe(selected, &next, timingCaption("1", "新调用", false))
		ts.observe(tr, &first, timingCaption("1", "旧调用定稿", true))
		time.Sleep(timing.Age - time.Second)
		ts.observe(selected, &next, timingCaption("1", "重复预览", false))
		if got := ts.estimate(tr); got != (routing.Timing{First: timingMS(10)}) {
			t.Fatal("新旧调用混用", got)
		}
		time.Sleep(time.Second)
		ts.observe(selected, &next, timingCaption("1", "迟到定稿", true))
		if got := ts.estimate(tr); got != (routing.Timing{}) {
			t.Fatal("过期样本被续期", got)
		}
	})
}

func TestLocalTimingBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ts localTimings
		tr := timingTransform()
		frame := timingCaption("1", "定稿", true)
		for i := 0; i <= timing.Limit; i++ {
			tr.model.Name = strconv.Itoa(i)
			var clock localTiming
			clock.begin()
			time.Sleep(time.Millisecond)
			ts.observe(tr, &clock, frame)
		}
		if len(ts.samples) != timing.Limit || ts.estimate(tr).First != timingMS(1) {
			t.Fatal("未限制样本数量或误删新样本")
		}
		tr.model.Name = "0"
		if ts.estimate(tr) != (routing.Timing{}) {
			t.Fatal("没有淘汰最旧的样本")
		}
		time.Sleep(timing.Age)
		var clock localTiming
		clock.begin()
		ts.observe(tr, &clock, frame)
		if len(ts.samples) != 1 {
			t.Fatal("写入时未清理旧样本")
		}
	})
}
