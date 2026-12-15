//go:build linux

package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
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
