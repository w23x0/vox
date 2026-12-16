package desktop

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

func previewBinding(t *testing.T, c *Core, b outputBinding) OutputPlan {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Call("planOutput", raw)
	if err != nil {
		t.Fatal(err)
	}
	return out.(OutputPlan)
}

func TestOutputPlanUsesSameSourceAndProcessingAsBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		image := routing.Info{Kind: routing.Image}
		text := routing.Info{Kind: routing.Text, Language: "zh"}
		voice := routing.Info{Kind: routing.Voice, Language: "zh"}
		var readers, speakers atomic.Int32
		read := testProcessor(image, text, 3*time.Millisecond, &readers)
		speak := testProcessor(text, voice, 7*time.Millisecond, &speakers)
		speak.OutputRate = 16000
		other := speak
		other.OutputRate = 48000
		c, err := New(Options{ConfigDir: t.TempDir(), Processors: map[string]Processor{"read": read, "other": other, "speak": speak}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		h := c.plugins
		r := textReceiver(t, h, "speaker", plugin.Private)
		r.p.manifest.Outputs[0].Kind = "voice"
		r.p.manifest.Outputs[0].Rate = 16000
		r.p.manifest.Inputs = []plugin.Port{{ID: "game", Name: "游戏画面", Kind: "image", Received: true}}
		r.inputs = map[string]*liveStream{}
		prior := routing.Timing{First: timingMS(11)}
		if err := h.receive(r, plugin.Message{Op: "open", ID: "game", Stream: 5, Elapsed: &prior}); err != nil {
			t.Fatal(err)
		}
		prior.First = timingMS(999)
		if err := h.receive(r, plugin.Message{Op: "subscribe", ID: "read", Stream: 5}); err != nil {
			t.Fatal(err)
		}
		in := r.inputs["game"]
		s := r.requests["read"]
		b := outputBinding{ID: "speaker", Port: "read", Revision: s.revision, Stream: in.ID, Processors: []string{"other", "read", "speak"}}
		before := h.snapshot()
		if len(before.Processors) != 3 || before.Processors[0].ID != "other" || before.Processors[2].Output.Rate != 16000 || s.rate != 16000 {
			t.Fatal(before)
		}
		before.Processors[0].ID = "改掉调用方副本"
		if h.snapshot().Processors[0].ID != "other" {
			t.Fatal("返回了宿主能力原件")
		}
		before = h.snapshot()
		plan := previewBinding(t, c, b)
		if plan.Index != 0 || len(plan.Paths) != 2 || plan.NeedsNegotiation || plan.Reuse || plan.Elapsed.First != timingMS(11) || plan.Paths[0].Timing.First.Known() {
			t.Fatalf("初始预检 %+v", plan)
		}
		steps := plan.Paths[0].Steps
		if len(steps) != 2 || steps[0].Processor != "read" || steps[1].Processor != "speak" || !strings.Contains(plan.Paths[1].Excluded, "48000") {
			t.Fatal(plan)
		}
		bad := b
		bad.Processors = []string{"other", "read"}
		if p := previewBinding(t, c, bad); p.Index != -1 || !strings.Contains(p.Reason, "16000") || !strings.Contains(p.Reason, "48000") {
			t.Fatal(p)
		}
		if err := c.bindOutput(bad); err == nil || !strings.Contains(err.Error(), "48000") {
			t.Fatal(err)
		}
		synctest.Wait()
		if !reflect.DeepEqual(before, h.snapshot()) || len(r.out) != 0 || readers.Load() != 0 || speakers.Load() != 0 || len(in.processing) != 0 {
			t.Fatal("预检改变了授权、处理或交付状态")
		}
		if err := c.bindOutput(b); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s.result == nil || s.result.reason != plan.Reason || s.result.stream.Rate != 16000 || readers.Load() != 1 || speakers.Load() != 1 {
			t.Fatal("实际执行与预检不一致")
		}
		h.mu.Lock()
		h.publish(in, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("OK")})
		h.mu.Unlock()
		synctest.Sleep(12 * time.Millisecond)
		b.Revision = s.revision
		plan = previewBinding(t, c, b)
		selected := plan.Paths[plan.Index]
		if !plan.Reuse || selected.Steps[0].Elapsed.First != timingMS(3) || selected.Steps[1].Elapsed.First != timingMS(7) || selected.Timing.First != (routing.Delay{Duration: 21 * time.Millisecond, Basis: routing.Estimated}) || selected.Timing.Final.Known() {
			t.Fatal(plan)
		}
		live := h.snapshot().Plugins[0].Requests[0].Path
		if live == nil || !reflect.DeepEqual(*live, selected) {
			t.Fatalf("当前订阅缺少实测分段 %+v", live)
		}
		live.Steps[0].Processor = "改掉调用方副本"
		if h.snapshot().Plugins[0].Requests[0].Path.Steps[0].Processor != "read" {
			t.Fatal("调用方改写了正在执行的步骤")
		}
		if err := h.bind(b.ID, b.Port, b.Revision, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := c.planOutput(b); err == nil {
			t.Fatal("撤销后旧版本仍能预检")
		}
		if err := c.bindOutput(b); err == nil {
			t.Fatal("撤销后旧版本仍能绑定")
		}
		if readers.Load()+speakers.Load() != 0 {
			t.Fatal("预检延长了处理寿命")
		}
	})
}

func TestOutputPlanDoesNotNegotiateOrCrossStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := New(Options{ConfigDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		h := c.plugins
		r := textReceiver(t, h, "target", plugin.Private)
		r.p.manifest.Inputs = []plugin.Port{{ID: "typed", Kind: "text", Language: "zh"}}
		r.inputs = map[string]*liveStream{}
		received := routing.Timing{First: timingMS(25)}
		msg := plugin.Message{Op: "open", ID: "typed", Stream: 1, Elapsed: &received}
		if err := h.receive(r, msg); err != nil {
			t.Fatal(err)
		}
		if err := h.receive(r, plugin.Message{Op: "subscribe", ID: "read", Stream: 1, Negotiation: "room"}); err != nil {
			t.Fatal(err)
		}
		src := r.inputs["typed"]
		imposter := h.openStream(StreamInfo{Kind: "text", Language: "zh"}, src.source)
		b := outputBinding{ID: "target", Port: "read", Revision: r.requests["read"].revision, Stream: imposter.ID}
		if _, err := c.planOutput(b); err == nil {
			t.Fatal("同名输入覆盖了指定实例")
		}
		b.Stream = 0
		if _, err := c.planOutput(b); err == nil {
			t.Fatal("未指定输入")
		}
		b.Stream = src.ID
		p := previewBinding(t, c, b)
		if !p.NeedsNegotiation || p.Index != 0 || len(p.Paths[0].Steps) != 0 || p.Paths[0].Timing != received || len(r.out) > 0 || r.requests["read"].pending != nil {
			t.Fatal(p)
		}
		synctest.Sleep(timing.Age)
		if previewBinding(t, c, b).Elapsed.First.Known() {
			t.Fatal("旧的第三方时间仍有效")
		}
		msg.Stream, msg.Elapsed = 2, nil
		if err := h.receive(r, msg); err != nil {
			t.Fatal(err)
		}
		if _, err := c.planOutput(b); err == nil || r.inputs["typed"].elapsed().First.Known() {
			t.Fatal("新实例继承了旧授权或耗时")
		}
	})
}
