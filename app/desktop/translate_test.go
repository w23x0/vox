//go:build linux

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// listenTestModel 每收到一帧声音，就给出一组固定的译文和原样的声音。
type listenTestModel struct{}

var listenTestCalls atomic.Int32

func init() {
	contract.Register("desktop-listening-test", listenTestModel{})
	contract.Register("desktop-speech-test", speechTestModel{})
}
func (listenTestModel) Open(json.RawMessage) (contract.Model, error) { return listenTestModel{}, nil }
func (listenTestModel) Spec() contract.Spec {
	return contract.Spec{Upstream: "test/live", Modes: []contract.Mode{contract.Duplex}, AudioIn: &contract.AudioFormat{Codec: "pcm16", Rate: 16000, Channels: 1}, AudioOut: &contract.AudioFormat{Codec: "pcm16", Rate: 24000, Channels: 1}, LiveTranslate: &contract.LiveTranslate{TextOnly: true, AutoSource: true, Targets: []string{"en", "zh"}}}
}
func (listenTestModel) Run(ctx context.Context, c contract.Call) error {
	listenTestCalls.Add(1)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case in, ok := <-c.In:
			if !ok {
				return nil
			}
			if in.Codec != contract.CodecPCM16 || len(in.Data) != 2 {
				return errors.New("wrong input")
			}
			for _, line := range []contract.Caption{
				{ID: "1", Text: "预", Role: contract.CaptionTarget},
				{ID: "1", Text: "预览", Role: contract.CaptionTarget},
				{ID: "1", Text: "定稿", Role: contract.CaptionTarget, Final: true},
				{ID: "1", Text: "迟到", Role: contract.CaptionTarget},
				{ID: "2", Text: "下一句", Role: contract.CaptionTarget, Final: true},
			} {
				b, _ := json.Marshal(line)
				if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
					return err
				}
			}
			if err := c.Out.Put(ctx, in); err != nil {
				return err
			}
		}
	}
}

// speechTestModel 只改声明。配置 "mute" 不能生成译音，"loud" 不能只出文字，"text" 不会翻译。
type speechTestModel struct {
	listenTestModel
	kind string
}

func (speechTestModel) Open(raw json.RawMessage) (contract.Model, error) {
	var m speechTestModel
	return m, json.Unmarshal(raw, &m.kind)
}

func (m speechTestModel) Spec() contract.Spec {
	s := m.listenTestModel.Spec()
	switch m.kind {
	case "mute":
		s.AudioOut = nil
	case "loud":
		s.LiveTranslate.TextOnly = false
	case "text":
		s.LiveTranslate = nil
	}
	return s
}

func (m speechTestModel) Run(ctx context.Context, c contract.Call) error {
	// 真实模型偶尔会给空的声音增量。
	if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16}); err != nil {
		return err
	}
	return m.listenTestModel.Run(ctx, c)
}

// testSource 是假的程序声音，打开时就给一帧。
type testSource struct {
	Recorder
	closed atomic.Int32
}

func (d *testSource) Close()          { d.closed.Add(1) }
func (d *testSource) Health() error   { return nil }
func (d *testSource) OnHealth(func()) {}
func (d *testSource) Programs() ([]audio.Program, error) {
	return []audio.Program{{ID: "game", Name: "游戏"}}, nil
}
func (d *testSource) CaptureProgram(id string, rate int, fn func([]byte)) (pipeline.Device, error) {
	if id != "game" || rate != 16000 {
		return nil, errors.New("wrong capture")
	}
	fn([]byte{1, 2})
	return d, nil
}

// useModels 不经渠道配置，直接按名字放进测试模型。
func useModels(t *testing.T, c *Core, profiles map[string]engine.Profile) {
	t.Helper()
	mustPlugin(t, c.tenant.Replace(profiles))
	b := *c.current()
	b.entries = nil
	for name := range profiles {
		b.entries = append(b.entries, channel.Entry{Profile: name, Model: name})
	}
	c.built.Store(&b)
}

func liveModels(names ...string) map[string]engine.Profile {
	out := map[string]engine.Profile{}
	for _, name := range names {
		out[name] = engine.Profile{Driver: "desktop-listening-test"}
	}
	return out
}

// receiver 是一个只收内容的插件进程，不真的启动。
func receiver(t *testing.T, h *pluginHost, id string, port plugin.Port, m plugin.Message) *process {
	t.Helper()
	port.ID = "read"
	if port.Scope == "" {
		port.Scope = plugin.Local
	}
	p := &installed{manifest: plugin.Manifest{ID: id, Outputs: []plugin.Port{port}}}
	ctx, cancel := context.WithCancel(h.ctx)
	r := &process{ctx: ctx, cancel: cancel, ready: true, p: p, out: make(chan delivery, 64),
		requests: map[string]*subscription{}, inputs: map[string]*liveStream{}}
	h.mu.Lock()
	p.run, h.plugins[id] = r, p
	h.mu.Unlock()
	m.Op, m.ID = "subscribe", "read"
	tell(t, h, r, m)
	return r
}

func tell(t *testing.T, h *pluginHost, r *process, m plugin.Message) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.receive(r, m); err != nil {
		t.Fatal(err)
	}
}

func refOf(h *pluginHost, r *process) requestRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return requestRef{r.p.manifest.ID, "read", r.requests["read"].revision}
}

func speak(h *pluginHost, s *liveStream) {
	h.mu.Lock()
	h.publish(s, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}})
	h.mu.Unlock()
	synctest.Wait()
}

type translateTest struct {
	*testing.T
	c      *Core
	h      *pluginHost
	source *liveStream
}

func newTranslate(t *testing.T) translateTest {
	c, _ := newCore(t)
	t.Cleanup(c.Close)
	profiles := liveModels("other")
	for _, kind := range []string{"live", "mute", "loud", "text"} {
		profiles[kind] = engine.Profile{Driver: "desktop-speech-test", Config: json.RawMessage(`"` + kind + `"`)}
	}
	useModels(t, c, profiles)
	return translateTest{t, c, c.plugins, openVoice(c.plugins)}
}

func openVoice(h *pluginHost) *liveStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.openStream(StreamInfo{Kind: "voice", Rate: 16000}, routing.Source{Session: "s", Origin: "game", Track: "mate"})
}

func (f translateTest) route(r *process, s *liveStream) error {
	ref := refOf(f.h, r)
	raw, _ := json.Marshal(map[string]any{"id": ref.ID, "port": ref.Port, "revision": ref.Revision, "source": "stream:" + jsonNumber(s.ID)})
	_, err := f.c.Call("setRoute", raw)
	return err
}

func jsonNumber(v uint64) string { b, _ := json.Marshal(v); return string(b) }

func (f translateTest) sessions(n int) {
	f.Helper()
	synctest.Wait()
	if got := len(f.c.tenant.Sessions()); got != n {
		f.Fatalf("应有 %d 次模型调用，实际 %d", n, got)
	}
}

// received 取出已交付的正文，返回信息类别。声音须原样到达并带模型的采样率。
func (f translateTest) received(r *process) (kinds string) {
	f.Helper()
	for len(r.out) > 0 {
		m := (<-r.out).msg
		if m.Op != "deliver" {
			continue
		}
		var pcm []byte
		if json.Unmarshal(m.Value, &pcm) == nil {
			if !bytes.Equal(pcm, []byte{1, 2}) || m.Rate != 24000 || m.Language != "zh" {
				f.Fatal("译音内容或格式错误", m)
			}
			kinds += "声"
		} else if !strings.HasSuffix(kinds, "字") {
			kinds += "字"
		}
	}
	return kinds
}

var zhCaptions, zhVoice = plugin.Port{Kind: "captions", Language: "zh"}, plugin.Port{Kind: "voice", Language: "zh"}

// 插件要哪类就给哪类。同一路声音、同一个模型和语种只调用一次，最后一份需求离开才停。
func TestTranslationSharedByKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTranslate(t)
		live := plugin.Message{Model: "live"}
		voice, captions := receiver(t, f.h, "voice", zhVoice, live), receiver(t, f.h, "captions", zhCaptions, live)
		mustPlugin(t, f.route(voice, f.source))
		if len(f.h.snapshot().Streams) != 2 {
			t.Fatal("没人要的译文也开放了")
		}
		// 译音的那次调用本来就带译文，另一个插件要译文时不再调用。
		mustPlugin(t, f.route(captions, f.source))
		f.sessions(1)
		speak(f.h, f.source)
		if a, b := f.received(voice), f.received(captions); a != "声" || b != "字" {
			t.Fatalf("收到了没有要求的类别 %q %q", a, b)
		}
		if i := captions.requests["read"].info(); i.Model != "live" || i.Input != f.source.ID || i.Stream == voice.requests["read"].stream {
			t.Fatal("状态没有写明模型和来源，或两类内容混成一路", i)
		}
		// 直接选用译文的第三方不维持调用。
		watcher := receiver(t, f.h, "watcher", plugin.Port{Kind: "captions"}, plugin.Message{})
		derived := captions.requests["read"].result.stream
		mustPlugin(t, f.route(watcher, derived))
		if i := watcher.requests["read"].info(); i.Model != "" || i.Input != derived.ID {
			t.Fatal("现成内容应原样交付", i)
		}
		mustPlugin(t, f.h.revoke(refOf(f.h, voice)))
		f.sessions(1)
		mustPlugin(t, f.h.revoke(refOf(f.h, captions)))
		f.sessions(0)
		if len(f.source.translations) != 0 || len(f.h.snapshot().Streams) != 1 || watcher.requests["read"].stream != 0 {
			t.Fatal("最后一份需求离开后没有释放")
		}
	})
}

func TestTranslationNotShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTranslate(t)
		live := plugin.Message{Model: "live"}
		first := receiver(t, f.h, "first", zhCaptions, live)
		mustPlugin(t, f.route(first, f.source))
		// 正在只出文字，译音需要另开一次。
		mustPlugin(t, f.route(receiver(t, f.h, "voice", zhVoice, live), f.source))
		f.sessions(2)
		mustPlugin(t, f.route(receiver(t, f.h, "model", zhCaptions, plugin.Message{Model: "other"}), f.source))
		mustPlugin(t, f.route(receiver(t, f.h, "language", plugin.Port{Kind: "captions", Language: "en"}, live), f.source))
		f.sessions(4)
		// 自称同一来源的另一路声音，也是另一路。
		same := openVoice(f.h)
		mustPlugin(t, f.route(receiver(t, f.h, "source", zhCaptions, live), same))
		f.sessions(5)
		f.h.mu.Lock()
		f.h.closeStream(f.source)
		f.h.mu.Unlock()
		f.sessions(1)
		if first.requests["read"].stream != 0 || f.route(first, f.source) == nil {
			t.Fatal("来源关闭后仍在交付或还能选")
		}
	})
	// 不能只出文字的模型本来就在生成声音，先要译文也能共用。
	synctest.Test(t, func(t *testing.T) {
		f := newTranslate(t)
		loud := plugin.Message{Model: "loud"}
		mustPlugin(t, f.route(receiver(t, f.h, "captions", zhCaptions, loud), f.source))
		mustPlugin(t, f.route(receiver(t, f.h, "voice", zhVoice, loud), f.source))
		f.sessions(1)
	})
}

// 做不到就说明原因，不换别的模型，也不拿另一类内容顶替。
func TestTranslationErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTranslate(t)
		for i, c := range []struct {
			port  plugin.Port
			model string
			want  string
		}{
			{zhCaptions, "", "没有写明"},
			{zhCaptions, "nobody", "nobody"},
			{zhCaptions, "text", "不能做实时翻译"},
			{zhVoice, "mute", "不能生成译音"},
			{plugin.Port{Kind: "captions", Language: "ja"}, "live", "不能翻成 ja"},
			{plugin.Port{Kind: "captions", Scope: plugin.Private}, "live", "先选好"},
			{plugin.Port{Kind: "voice", Language: "zh", Rate: 48000}, "live", "24000"},
			{plugin.Port{Kind: "image"}, "live", "不能变成"},
		} {
			r := receiver(t, f.h, "r"+jsonNumber(uint64(i)), c.port, plugin.Message{Model: c.model})
			if err := f.route(r, f.source); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%+v %q：%v", c.port, c.model, err)
			}
		}
		f.sessions(0)
		mustPlugin(t, f.route(receiver(t, f.h, "captions", zhCaptions, plugin.Message{Model: "mute"}), f.source))
	})
}

// fakeTranslator 不经过模型，直接控制打开和产出。
func fakeTranslator(open func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (func() error, error)) *translator {
	return &translator{key: translationKey{model: "fake", language: "zh", generation: 1}, inputRate: 16000, valid: func() bool { return true }, open: open}
}

func TestTranslationOpening(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	r := receiver(t, h, "reader", zhCaptions, plugin.Message{Model: "fake"})
	s := openVoice(h)
	opened := make(chan struct{})
	slow := fakeTranslator(func(ctx context.Context, _ <-chan contract.Frame, _ func(contract.Frame) error) (func() error, error) {
		close(opened)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	})
	stale := refOf(h, r)
	done := make(chan error, 1)
	go func() { done <- h.bind(stale, s, slow, "") }()
	<-opened
	tell(t, h, r, plugin.Message{Op: "subscribe", ID: "read", Target: "另一个人"})
	if <-done == nil {
		t.Fatal("打开期间改了需求，旧的选择仍然生效")
	}
	if h.bind(stale, s, slow, "") == nil {
		t.Fatal("旧版本还能再选")
	}
	broken := fakeTranslator(func(context.Context, <-chan contract.Frame, func(contract.Frame) error) (func() error, error) {
		return nil, errors.New("模拟启动失败")
	})
	if err := h.bind(refOf(h, r), s, broken, ""); err == nil || !strings.Contains(err.Error(), "模拟启动失败") {
		t.Fatal(err)
	}
	if i := h.snapshot().Plugins[0].Requests[0]; i.Stream != 0 || !strings.Contains(i.Problem, "模拟启动失败") || len(h.snapshot().Streams) != 1 {
		t.Fatal("启动失败有遗留或没说原因", i)
	}
}

func TestTranslationRejectsWrongOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		t.Cleanup(h.close)
		r := receiver(t, h, "reader", zhCaptions, plugin.Message{Model: "fake"})
		s := openVoice(h)
		echo := fakeTranslator(func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (func() error, error) {
			return func() error { return emit(<-in) }, nil // 错误实现：把原声当译文交出来
		})
		mustPlugin(t, h.bind(refOf(h, r), s, echo, ""))
		speak(h, s)
		if len(r.out) != 1 || (<-r.out).msg.Op != "end" || r.requests["read"].info().Problem == "" {
			t.Fatal("没有拦下类型不符的内容")
		}
	})
}

func TestSubscriptionInput(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	r := receiver(t, h, "receiver", plugin.Port{Kind: "voice", Scope: plugin.Private}, plugin.Message{})
	r.p.manifest.Inputs = []plugin.Port{{ID: "mic", Kind: "voice"}}
	open := func(serial uint64) { tell(t, h, r, plugin.Message{Op: "open", ID: "mic", Stream: serial, Rate: 16000}) }
	open(7)
	own := r.inputs["mic"]
	tell(t, h, r, plugin.Message{Op: "subscribe", ID: "read", Stream: 7, Rate: 48000})
	if i := r.requests["read"].info(); i.Input != own.ID || i.Rate != 48000 {
		t.Fatal(i)
	}
	if h.bind(refOf(h, r), own, nil, "") == nil {
		t.Fatal("采样率不符仍推送")
	}
	tell(t, h, r, plugin.Message{Op: "subscribe", ID: "read", Stream: 7, Rate: 16000})
	if h.bind(refOf(h, r), openVoice(h), nil, "") == nil {
		t.Fatal("接上了需求限定之外的来源")
	}
	stale := refOf(h, r)
	mustPlugin(t, h.revoke(stale))
	if h.bind(stale, own, nil, "") == nil {
		t.Fatal("撤销前的选择仍然可用")
	}
	mustPlugin(t, h.bind(refOf(h, r), own, nil, ""))
	open(8)
	if len(r.requests) != 0 || len(r.out) != 1 || (<-r.out).msg.Op != "end" {
		t.Fatal("同名来源继承了旧订阅")
	}
}

// 需要协商的需求：对方确认前不启动模型，确认只能用一次，模型重建后作废。
func TestCandidateIsSingleUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTranslate(t)
		h := f.h
		r := receiver(t, h, "sender", plugin.Port{Kind: "captions", Language: "zh", Scope: plugin.Private}, plugin.Message{Model: "live"})
		next := func(op string) plugin.Message {
			t.Helper()
			synctest.Wait()
			select {
			case d := <-r.out:
				if d.msg.Op != op {
					t.Fatalf("等待 %s，收到 %s", op, d.msg.Op)
				}
				return d.msg
			default:
				t.Fatalf("缺少 %s", op)
			}
			return plugin.Message{}
		}
		propose := func(scope string) (plugin.Message, plugin.Candidates) {
			t.Helper()
			tell(t, h, r, plugin.Message{Op: "subscribe", ID: "read", Negotiation: scope, Model: "live"})
			mustPlugin(t, f.route(r, f.source))
			m := next("candidates")
			var c plugin.Candidates
			if plugin.Decode(m.Value, &c) != nil || bytes.Contains(m.Value, []byte("live")) || len(c.Options) != 1 {
				t.Fatalf("候选不对或泄露了模型名 %s", m.Value)
			}
			if i := r.requests["read"].info(); i.Input != f.source.ID || i.Stream != 0 || !i.Pending || i.Model != "live" {
				t.Fatal(i)
			}
			return plugin.Message{Op: "activate", ID: "read", Revision: m.Revision, Choice: c.Options[0].ID}, c
		}
		stale, prior := propose("scope-1")
		mustPlugin(t, h.revoke(refOf(h, r)))
		next("end")
		forged, offer := propose("scope-2")
		if prior.Input == offer.Input || prior.Options[0].ID == offer.Options[0].ID {
			t.Fatal("不同协商沿用了匿名编号")
		}
		tell(t, h, r, stale)
		forged.Choice = stale.Choice
		tell(t, h, r, forged)
		next("end")
		valid, again := propose("scope-2")
		if again.Options[0].ID != offer.Options[0].ID {
			t.Fatal("同一协商无法核对相同处理")
		}
		f.sessions(0)
		tell(t, h, r, valid)
		tell(t, h, r, valid)
		speak(h, f.source)
		f.sessions(1)
		next("deliver")
		for len(r.out) > 0 {
			<-r.out
		}
		// 同一路来源再次协商时，带上刚才实测的耗时。
		tell(t, h, r, plugin.Message{Op: "unsubscribe", ID: "read"})
		f.sessions(0)
		next("end")
		old, timed := propose("scope-3")
		if !timed.Options[0].Elapsed.Final.Known() {
			t.Fatal("缺少以往的耗时")
		}
		useModels(t, f.c, map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}})
		tell(t, h, r, old)
		next("end")
		f.sessions(0)
		if r.requests["read"].problem == "" {
			t.Fatal("没有说明模型配置已改变")
		}
		last, fresh := propose("scope-3")
		if last.Choice == old.Choice || fresh.Options[0].Elapsed != (routing.Timing{}) {
			t.Fatal("同名新模型沿用了旧编号或耗时")
		}
		h.mu.Lock()
		h.closeStream(f.source)
		h.mu.Unlock()
		next("end")
		tell(t, h, r, last)
		f.sessions(0)
	})
}

func timingMS(ms int) routing.Delay {
	return routing.Delay{Basis: routing.Measured, Duration: time.Duration(ms) * time.Millisecond}
}

// 从送进第一帧声音算到第一条看得懂的译文，同一句的定稿另记。
func TestTranslationTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		t.Cleanup(h.close)
		r := receiver(t, h, "reader", zhCaptions, plugin.Message{Model: "fake"})
		s := openVoice(h)
		caption := func(id, text string, final bool) contract.Frame {
			b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: id, Text: text, Final: final})
			return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
		}
		tr := fakeTranslator(func(ctx context.Context, in <-chan contract.Frame, emit func(contract.Frame) error) (func() error, error) {
			return func() error {
				<-in
				time.Sleep(10 * time.Millisecond)
				_ = emit(caption("1", " ", false))
				time.Sleep(10 * time.Millisecond)
				_ = emit(caption("1", "你", false))
				_ = emit(caption("2", "另一句", true))
				time.Sleep(35 * time.Millisecond)
				_ = emit(caption("1", "你好", true))
				time.Sleep(time.Second)
				_ = emit(caption("3", "下一句", true))
				<-ctx.Done()
				return ctx.Err()
			}, nil
		})
		mustPlugin(t, h.bind(refOf(h, r), s, tr, ""))
		time.Sleep(time.Second) // 开始说话前的等待不算
		speak(h, s)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		h.mu.Lock()
		defer h.mu.Unlock()
		want := routing.Timing{First: timingMS(20), Final: timingMS(55)}
		if got := s.samples[sampleKey{tr.key, "captions"}].Current(); got != want {
			t.Fatal(got)
		}
		if r.requests["read"].result.stream.elapsed().First.Known() {
			t.Fatal("来源没报告起点时，总耗时应是未知")
		}
	})
}
