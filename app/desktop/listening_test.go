//go:build linux

package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

type listenTestModel struct{}

var listenTestCalls atomic.Int32

func init()                                                          { contract.Register("desktop-listening-test", listenTestModel{}) }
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

type testSource struct {
	Recorder
	written atomic.Int32
	closed  atomic.Int32
}

func (d *testSource) Close()          { d.closed.Add(1) }
func (d *testSource) Health() error   { return nil }
func (d *testSource) OnHealth(func()) {}
func (d *testSource) Write(b []byte)  { d.written.Add(int32(len(b))) }
func (d *testSource) Programs() ([]audio.Program, error) {
	return []audio.Program{{ID: "game", Name: "游戏"}}, nil
}
func (d *testSource) ListenPlayer(rate int) (listenPlayer, error) {
	if rate != 24000 {
		return nil, errors.New("wrong rate")
	}
	return d, nil
}
func (d *testSource) CaptureProgram(id string, rate int, fn func([]byte)) (listenCapture, error) {
	if id != "game" || rate != 16000 {
		return nil, errors.New("wrong capture")
	}
	fn([]byte{1, 2})
	return d, nil
}

func TestListeningReusesStream(t *testing.T) {
	c, _ := newCore(t)
	defer c.Close()
	device := &testSource{}
	c.recorder = device
	mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
	c.plugins.start()
	id := installExample(t, c.plugins, "notebook")
	enabledPlugin(t, c.plugins, id, true)
	before := listenTestCalls.Load()
	opt := ListenOptions{Program: "game", Profile: "live", Language: "zh", Playback: true}
	mustPlugin(t, c.startListening(opt))
	current := c.listening().Output
	display := selectDisplay(t, c.plugins, current)
	awaitWorkspace(t, c.plugins, func(Workspace) bool { return display.has("下一句") && device.written.Load() > 0 })
	if items := display.lines(); len(items) != 2 || items[0].Text != "定稿" {
		t.Fatalf("字幕重复或被覆盖 %+v", items)
	}
	bindPlugin(t, c.plugins, id, current)
	mustPlugin(t, c.plugins.viewSource(display.ref, current, false))
	awaitWorkspace(t, c.plugins, func(w Workspace) bool { return len(display.lines()) == 0 && len(readBook(c.plugins, w, id)) == 2 })
	enabledPlugin(t, c.plugins, id, false)
	mustPlugin(t, c.plugins.viewSource(display.ref, current, true))
	if !display.has("下一句") || listenTestCalls.Load() != before+1 {
		t.Fatal("切换显示时重新翻译或丢失字幕")
	}
	c.stopListening()
	if len(c.tenant.Sessions()) != 0 || len(c.plugins.snapshot().Streams) != 0 || device.closed.Load() != 2 {
		t.Fatal("本机设备或模型未释放")
	}

	// 插件提供的声音停止时，结束依赖它的模型和字幕，不动其他来源。
	h := c.plugins
	h.mu.Lock()
	s := h.openStream(StreamInfo{Name: "game", Kind: "voice", Rate: 16000, Received: true}, routing.Source{Session: "new"})
	h.mu.Unlock()
	opt.Program = ""
	opt.Stream = s.ID
	opt.Playback = false
	mustPlugin(t, c.startListening(opt))
	display.stream = c.listening().Output
	if display.stream == current || len(display.lines()) != 0 {
		t.Fatal("新来源不能复用旧授权")
	}
	mustPlugin(t, h.viewSource(display.ref, display.stream, true))
	h.mu.Lock()
	h.publish(s, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}})
	h.mu.Unlock()
	awaitWorkspace(t, h, func(w Workspace) bool { return display.has("下一句") })
	h.mu.Lock()
	h.closeStream(s)
	h.mu.Unlock()
	for end := time.Now().Add(2 * time.Second); c.listening().Active; {
		if time.Now().After(end) {
			t.Fatal("插件关闭后模型仍在运行")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(h.snapshot().Streams) > 0 || len(c.tenant.Sessions()) > 0 {
		t.Fatal("遗留旧流")
	}
}

func TestCollaborationMicHasItsOwnLifetime(t *testing.T) {
	c, _ := newCore(t)
	defer c.Close()
	c.recorder = &fakeRecorder{tone: true}
	mustPlugin(t, c.setCollaborationMic(true))
	h := c.plugins
	w := h.snapshot()
	if !w.MicrophoneOn() || len(w.Streams) != 1 || len(w.Plugins) != 0 {
		t.Fatal("开启采集时不应自动翻译或发送")
	}
	id := w.Streams[0].ID
	mustPlugin(t, h.pause(true))
	p := installExample(t, h, "notebook")
	enabledPlugin(t, h, p, true)
	awaitWorkspace(t, h, func(w Workspace) bool { return len(w.Streams) == 2 })
	enabledPlugin(t, h, p, false)
	if !h.snapshot().MicrophoneOn() {
		t.Fatal("插件停用不应影响另开的麦克风")
	}
	mustPlugin(t, c.setCollaborationMic(false))
	if len(h.snapshot().Streams) != 0 {
		t.Fatal("关闭后仍在采集")
	}
	mustPlugin(t, c.setCollaborationMic(true))
	if h.snapshot().Streams[0].ID == id {
		t.Fatal("重新采集沿用了上一次的授权")
	}
}

func TestListeningIndependentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newCore(t)
		defer c.Close()
		device := &testSource{}
		c.recorder = device
		mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
		before := listenTestCalls.Load()
		params := json.RawMessage(`{"program":"game","profile":"live","language":"zh","playback":true}`)
		type reply struct {
			v   any
			err error
		}
		replies := make(chan reply, 2)
		for range 2 {
			go func() {
				v, err := c.Call("listen", params)
				replies <- reply{v, err}
			}()
		}
		a, b := <-replies, <-replies
		mustPlugin(t, a.err)
		mustPlugin(t, b.err)
		one, two := a.v.(Listening), b.v.(Listening)
		synctest.Wait()
		if one.ID == 0 || one.ID == two.ID || one.Output == 0 || one.Output != two.Output ||
			listenTestCalls.Load() != before+1 || device.written.Load() != 2 || len(c.tenant.Sessions()) != 1 {
			t.Fatal("并发需求重复采集、播放或调用模型")
		}
		w := c.plugins.snapshot()
		if len(w.Streams) != 1 || w.Streams[0].ID != one.Output || w.MicrophoneOn() {
			t.Fatal("程序原声不应对外开放")
		}
		if _, err := c.Call("stopListening", nil); err == nil {
			t.Fatal("多项请求时不能猜测要停止的请求")
		}
		ref := func(id uint64) json.RawMessage {
			raw, _ := json.Marshal(map[string]uint64{"id": id})
			return raw
		}
		end, err := c.Call("stopListening", ref(one.ID))
		mustPlugin(t, err)
		state, err := c.Call("listening", ref(two.ID))
		mustPlugin(t, err)
		if end.(Listening).Active || !state.(Listening).Active || state.(Listening).Output != two.Output ||
			len(c.tenant.Sessions()) != 1 || device.closed.Load() != 0 {
			t.Fatal("停止一个使用者中断了另一个")
		}
		other, err := c.Call("listen", json.RawMessage(`{"program":"game","profile":"live","language":"en"}`))
		mustPlugin(t, err)
		if other.(Listening).Output == two.Output || len(c.tenant.Sessions()) != 2 {
			t.Fatal("不同结果不能沿用同一处理")
		}
		_, err = c.Call("stopListening", ref(two.ID))
		mustPlugin(t, err)
		if device.closed.Load() != 1 || len(c.tenant.Sessions()) != 1 {
			t.Fatal("只应释放不再需要的播放器和会话")
		}
		_, err = c.Call("stopListening", nil)
		mustPlugin(t, err)
		if len(c.plugins.snapshot().Streams) != 0 || len(c.tenant.Sessions()) != 0 || device.closed.Load() != 2 {
			t.Fatal("最后一份请求未释放共享采集和会话")
		}
	})
}

func TestListeningMicSourceEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newCore(t)
		defer c.Close()
		mic := &collaborationRecorder{}
		c.recorder = mic
		mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
		mustPlugin(t, c.setCollaborationMic(true))
		mustPlugin(t, c.setCollaborationMic(true))
		input := c.plugins.snapshot().Streams[0]
		o := ListenOptions{Profile: "live", Stream: input.ID, Language: "zh"}
		mustPlugin(t, c.startListening(o))
		mustPlugin(t, c.startListening(o))
		mic.put([]byte{1, 2})
		synctest.Wait()
		if len(c.tenant.Sessions()) != 1 || len(c.plugins.snapshot().Streams) != 2 {
			t.Fatal("麦克风输入没有共享处理")
		}
		mustPlugin(t, c.setCollaborationMic(false))
		synctest.Wait()
		if c.listening().Active || len(c.tenant.Sessions()) != 0 || len(c.plugins.snapshot().Streams) != 0 || mic.put != nil {
			t.Fatal("关闭麦克风后仍在处理")
		}
		mustPlugin(t, c.setCollaborationMic(true))
		if err := c.startListening(o); err == nil || len(c.tenant.Sessions()) != 0 {
			t.Fatal("新一轮采集复用了旧流授权")
		}
	})
}

func TestListeningRejectsChangedConfiguration(t *testing.T) {
	c, _ := newCore(t)
	defer c.Close()
	device := &testSource{}
	c.recorder = device
	mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
	tr, rate, err := c.translation(ListenOptions{Profile: "live", Language: "zh", Playback: true})
	mustPlugin(t, err)
	before := listenTestCalls.Load()
	// 模拟选定模型后重建渠道，即便 profile 名称与声明未变也要重新获得授权。
	replacement := *c.built.Load()
	c.built.Store(&replacement)
	if _, err := c.processAudio("game", 0, rate, tr); err == nil {
		t.Fatal("改配置后仍使用旧的模型授权")
	}
	// 候选已失效，只需归还本次采集，连播放器也不应打开。
	if listenTestCalls.Load() != before || len(c.tenant.Sessions()) != 0 || device.closed.Load() != 1 ||
		len(c.plugins.snapshot().Streams) != 0 {
		t.Fatal("启动失败仍调用了模型或未释放设备")
	}
}

func TestReplacementDoesNotAdoptLiveProcessing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newCore(t)
		t.Cleanup(c.Close)
		h := c.plugins
		profile := map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}
		mustPlugin(t, c.tenant.Replace(profile))
		source := h.openStream(StreamInfo{Kind: "voice", Rate: 16000}, routing.Source{Session: "s", Origin: "a", Track: "mic"})
		r := textReceiver(t, h, "sender", plugin.Private)
		r.p.manifest.Outputs[0].Kind = "captions"
		tr, _, err := c.translation(ListenOptions{Profile: "live", Language: "zh"})
		mustPlugin(t, err)
		old := requestLocal(t, h, source, tr.model.Output, tr)
		h.mu.Lock()
		h.publish(source, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}})
		h.mu.Unlock()
		synctest.Wait()
		prepare := func(tr localTransform) (plugin.Message, plugin.Option) {
			t.Helper()
			h.mu.Lock()
			err := h.receive(r, plugin.Message{Op: "subscribe", ID: "read", Negotiation: "same"})
			h.mu.Unlock()
			mustPlugin(t, err)
			mustPlugin(t, h.bind("sender", "read", r.requests["read"].revision, source.ID, tr))
			msg := (<-r.out).msg
			var offer plugin.Candidates
			if msg.Op != "candidates" || plugin.Decode(msg.Value, &offer) != nil || len(offer.Options) != 1 {
				t.Fatal(msg)
			}
			return plugin.Message{Op: "activate", ID: msg.ID, Choice: offer.Options[0].ID, Revision: msg.Revision}, offer.Options[0]
		}
		activate := func(msg plugin.Message) {
			t.Helper()
			h.mu.Lock()
			err := h.receive(r, msg)
			h.mu.Unlock()
			mustPlugin(t, err)
			synctest.Wait()
		}
		stale, prior := prepare(tr)
		if !prior.Elapsed.Final.Known() {
			t.Fatal("缺少已运行处理的计时")
		}
		// 只替换底座租户，保持宿主配置对象、来源、协商范围和模型名都相同。
		mustPlugin(t, c.tenant.Replace(profile))
		activate(stale)
		if msg := (<-r.out).msg; msg.Op != "end" || r.requests["read"].result != nil || r.requests["read"].problem == "" || old.steps[0].users != 1 || len(c.tenant.Sessions()) != 1 {
			t.Fatal("复用了旧授权或中断已有处理", msg)
		}
		replacement, _, err := c.translation(ListenOptions{Profile: "live", Language: "zh"})
		mustPlugin(t, err)
		next, option := prepare(replacement)
		if next.Choice == stale.Choice || option.Elapsed != (routing.Timing{}) {
			t.Fatal("同名新配置沿用了旧别名或历史耗时", option)
		}
		activate(next)
		if result := r.requests["read"].result; result == nil || result.stream == old.stream || len(c.tenant.Sessions()) != 2 {
			t.Fatal("重新授权后没有打开独立调用")
		}
		activate(plugin.Message{Op: "unsubscribe", ID: "read"})
		if len(c.tenant.Sessions()) != 1 {
			t.Fatal("撤销新订阅不应影响旧调用")
		}
	})
}
