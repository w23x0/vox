package desktop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// 模拟从图片读取文字。与音频、翻译、模型租户和外部进程无关。
type imageReader struct {
	opened, frames, closed atomic.Int32
}

func (r *imageReader) transform() localTransform {
	return localTransform{
		name: "读图",
		model: routing.Model{At: localNode, Name: "read", Payment: routing.Own, Available: true, Authorized: true,
			Input: routing.Info{Kind: routing.Image}, Output: routing.Info{Kind: routing.Text, Language: "zh"}},
		open: func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (localRun, error) {
			r.opened.Add(1)
			return func() error {
				defer r.closed.Add(1)
				for {
					select {
					case <-ctx.Done():
						return context.Cause(ctx)
					case f := <-in:
						r.frames.Add(1)
						if err := emit(contract.Text(string(f.Data))); err != nil {
							return err
						}
					}
				}
			}, nil
		},
	}
}

func requestLocal(t *testing.T, h *pluginHost, input *liveStream, want routing.Info, allowed ...localTransform) *localResult {
	t.Helper()
	h.mu.Lock()
	result, err := h.resolve(input, want, allowed...)
	h.mu.Unlock()
	if err == nil {
		err = result.start()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(result.release)
	return result
}

func textReceiver(t *testing.T, h *pluginHost, id, scope string) *process {
	t.Helper()
	p := &installed{manifest: plugin.Manifest{ID: id, Outputs: []plugin.Port{
		{ID: "read", Kind: "text", Language: "zh", Scope: scope, Name: "接收文字"},
	}}}
	ctx, cancel := context.WithCancel(h.ctx)
	r := &process{ctx: ctx, cancel: cancel, ready: true, p: p, out: make(chan delivery, 16), requests: make(map[string]*subscription)}
	p.run, h.plugins[id] = r, p
	if err := h.receive(r, plugin.Message{Op: "subscribe", ID: "read"}); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLocalFlowSharedRequestsAndDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		t.Cleanup(h.close)
		one := textReceiver(t, h, "one", plugin.Local)
		two := textReceiver(t, h, "two", plugin.Private)
		other := textReceiver(t, h, "other", plugin.Local)
		source := h.openStream(StreamInfo{Kind: "image", Provider: "camera"}, routing.Source{Session: "s", Origin: "u", Track: "pic"})
		r := new(imageReader)
		tr := r.transform()
		a := requestLocal(t, h, source, tr.model.Output, tr)
		b := requestLocal(t, h, source, tr.model.Output, tr)
		if a.id == b.id || a.stream != b.stream || r.opened.Load() != 1 || a.stream.source != source.source {
			t.Fatal("两份需求没有共享同一次处理或来源丢失")
		}
		direct := requestLocal(t, h, a.stream, tr.model.Output, tr)
		if direct.stream != a.stream || len(direct.steps) != 0 {
			t.Fatal("已有结果没有直接交付")
		}
		deliver := func(text string) {
			h.mu.Lock()
			h.publish(source, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte(text)})
			h.mu.Unlock()
			synctest.Wait()
		}
		check := func(p *process, op, value string) {
			t.Helper()
			select {
			case d := <-p.out:
				if d.msg.Op != op || string(d.msg.Value) != value || op == "deliver" && d.stream != a.stream.ID {
					t.Fatalf("意外的交付 %+v", d.msg)
				}
			default:
				t.Fatalf("缺少 %s", op)
			}
		}
		bind := func(id string, p *process, stream uint64) {
			t.Helper()
			if err := h.bind(id, "read", p.requests["read"].revision, stream); err != nil {
				t.Fatal(err)
			}
		}
		rev := one.requests["read"].revision
		if h.bind("one", "read", rev, source.ID) == nil {
			t.Fatal("仅选择图片的端口自行取得了已处理的文字")
		}
		deliver("授权前")
		bind("one", one, a.stream.ID)
		bind("two", two, b.stream.ID)
		deliver("共享")
		check(one, "deliver", `"共享"`)
		check(two, "deliver", `"共享"`)
		if len(other.out) != 0 || r.frames.Load() != 2 {
			t.Fatal("自动跨插件绑定或重复处理")
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if !errors.Is(a.wait(ctx), context.Canceled) {
			t.Fatal("未独立取消")
		}
		a.release()
		if err := h.pause(true); err != nil {
			t.Fatal(err)
		}
		check(one, "pause", "")
		check(two, "pause", "")
		deliver("本机")
		check(one, "deliver", `"本机"`)
		bind("one", one, 0)
		check(one, "end", "")
		if err := h.pause(false); err != nil {
			t.Fatal(err)
		}
		check(one, "pause", "")
		check(two, "pause", "")
		deliver("恢复")
		check(two, "deliver", `"恢复"`)
		if len(one.out) != 0 || r.opened.Load() != 1 || r.closed.Load() != 0 {
			t.Fatal("撤销一份需求影响了另一份需求或沿用旧绑定")
		}

		b.release()
		check(two, "end", "")
		if len(h.snapshot().Streams) != 1 || r.closed.Load() != 1 || two.requests["read"].stream != 0 {
			t.Fatal("直接订阅延长了处理或最后一份需求未释放")
		}
		next := requestLocal(t, h, source, tr.model.Output, tr)
		if next.stream.ID == a.stream.ID || h.bind("one", "read", rev, next.stream.ID) == nil {
			t.Fatal("重新处理沿用了旧编号或授权")
		}
	})
}

func TestLocalFlowSelectionAndIsolation(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	t.Cleanup(h.close)
	claimed := routing.Source{Session: "same", Origin: "same", Track: "same"}
	a := h.openStream(StreamInfo{Kind: "image", Provider: "one"}, claimed)
	b := h.openStream(StreamInfo{Kind: "image", Provider: "two"}, claimed)
	reader, denied := new(imageReader), new(imageReader)
	tr, blocked := reader.transform(), denied.transform()
	blocked.model.Name, blocked.model.Authorized = "blocked", false
	want := tr.model.Output
	first := requestLocal(t, h, a, want, blocked, tr)
	second := requestLocal(t, h, b, want, tr)
	if first.stream == second.stream || reader.opened.Load() != 2 || denied.opened.Load() != 0 {
		t.Fatal("混用了插件或执行了未选中的模型")
	}
	for _, change := range []func(*routing.Model){
		func(m *routing.Model) { m.Authorized = false },
		func(m *routing.Model) { m.Available = false },
		func(m *routing.Model) { m.AtLimit = true },
		func(m *routing.Model) { m.Payment = routing.Service },
		func(m *routing.Model) { m.Payment = routing.Delegated },
		func(m *routing.Model) { m.Via = "other" },
		func(m *routing.Model) { m.Input.Language = "en" },
	} {
		bad := tr
		change(&bad.model)
		h.mu.Lock()
		_, err := h.resolve(a, want, bad)
		h.mu.Unlock()
		if err == nil {
			t.Fatalf("已有处理绕过了本次授权或能力限制 %+v", bad.model)
		}
	}
	for _, change := range []func(*localTransform){
		func(t *localTransform) { t.model.Name = "different" },
		func(t *localTransform) { t.model.Output.Language = "ja" },
		func(t *localTransform) { t.variant = "other" },
		func(t *localTransform) { t.config = &built{} },
	} {
		other := tr
		change(&other)
		result := requestLocal(t, h, a, other.model.Output, other)
		if result.stream == first.stream {
			t.Fatal("不同模型、语种、参数或配置共享了处理")
		}
		result.release()
	}
	h.mu.Lock()
	h.closeStream(a)
	_, stale := h.resolve(a, want, tr)
	h.mu.Unlock()
	if first.wait(t.Context()) == nil || stale == nil || len(h.snapshot().Streams) != 2 {
		t.Fatal("来源关闭没有仅撤销依赖它的需求")
	}
	second.release()
	if reader.closed.Load() != reader.opened.Load() {
		t.Fatal("处理未全部释放")
	}
}

func TestLocalFlowIntermediateResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		t.Cleanup(h.close)
		src := h.openStream(StreamInfo{Kind: "image"}, routing.Source{})
		reader := new(imageReader)
		read := reader.transform()
		// 第二步只需要文字。输出测试用的语音帧，验证中间文字没有连带开放。
		speak := localTransform{
			name: "朗读", rate: 16000,
			model: routing.Model{At: localNode, Name: "speak", Payment: routing.Own, Authorized: true, Available: true,
				Input: read.model.Output, Output: routing.Info{Kind: routing.Voice, Language: "zh"}},
			open: func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (localRun, error) {
				return func() error {
					for {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case text := <-in:
							if err := emit(contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: text.Data}); err != nil {
								return err
							}
						}
					}
				}, nil
			},
		}
		voice := requestLocal(t, h, src, speak.model.Output, speak, read)
		if len(voice.steps) != 2 || len(h.snapshot().Streams) != 2 || h.snapshot().MicrophoneOn() {
			t.Fatal("未按选路顺序组合，额外公开了文字或误报麦克风")
		}
		text := requestLocal(t, h, src, read.model.Output, read)
		if text.stream != voice.steps[1].input || reader.opened.Load() != 1 || len(h.snapshot().Streams) != 3 {
			t.Fatal("新增文字需求没有复用处理")
		}
		text.release()
		if len(h.snapshot().Streams) != 2 || reader.closed.Load() != 0 {
			t.Fatal("文字授权未撤回或朗读依赖的上游被提前停止")
		}
		h.mu.Lock()
		h.publish(src, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("AB")})
		h.mu.Unlock()
		synctest.Wait()
		if reader.frames.Load() != 1 {
			t.Fatal("撤销中间结果访问后整条路径停止")
		}
		voice.release()
		if reader.closed.Load() != 1 || len(h.snapshot().Streams) != 1 {
			t.Fatal("最后撤销没有释放整条路径")
		}
	})
}

func TestLocalFlowOpenFailure(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	t.Cleanup(h.close)
	src := h.openStream(StreamInfo{Kind: "image"}, routing.Source{})
	reader := new(imageReader)
	read := reader.transform()
	failed := errors.New("模拟启动失败")
	broken := read
	broken.open = func(context.Context, <-chan contract.Frame, func(contract.Frame) error) (localRun, error) {
		return nil, failed
	}
	after := read
	after.model.Input = read.model.Output
	after.model.Output = routing.Info{Kind: routing.Captions}
	h.mu.Lock()
	result, err := h.resolve(src, after.model.Output, broken, after)
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := result.start(); !errors.Is(err, failed) {
		t.Fatalf("未报告启动失败 %v", err)
	}
	if reader.opened.Load() != 0 || len(src.processing) != 0 || len(h.snapshot().Streams) != 1 {
		t.Fatal("上游启动失败仍调用下游，或遗留了处理和输出")
	}
	ok := requestLocal(t, h, src, read.model.Output, read)
	ok.release()
	if reader.opened.Load() != 1 || reader.closed.Load() != 1 {
		t.Fatal("失败后无法正常重试")
	}
}

func TestLocalFlowRejectsWrongOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		t.Cleanup(h.close)
		receiver := textReceiver(t, h, "reader", plugin.Local)
		src := h.openStream(StreamInfo{Kind: "image"}, routing.Source{})
		tr := new(imageReader).transform()
		tr.open = func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (localRun, error) {
			return func() error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case frame := <-in:
					return emit(frame) // 错误实现：未经允许直接返回原图
				}
			}, nil
		}
		result := requestLocal(t, h, src, tr.model.Output, tr)
		if err := h.bind("reader", "read", receiver.requests["read"].revision, result.stream.ID); err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		h.publish(src, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("private")})
		h.mu.Unlock()
		if result.wait(t.Context()) == nil || len(receiver.out) != 1 || (<-receiver.out).msg.Op != "end" {
			t.Fatal("未拒绝越出授权类型的结果")
		}
	})
}
