package desktop

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/plugin"
)

func TestNotifyCall(t *testing.T) {
	h := &pluginHost{core: &Core{}}
	r := &process{p: &installed{}}
	params := json.RawMessage(`{"summary":"标题","body":"内容"}`)
	var got string
	h.core.notify = func(summary, body string) { got = summary + "：" + body }
	if _, err := h.callHost(r, "notify.show", "", params); err != nil || got != "标题：内容" {
		t.Fatalf("通知内容不对：%q %v", got, err)
	}
	got = ""
	h.core.windowOpen.Store(true)
	if _, err := h.callHost(r, "notify.show", "", params); err != nil || got != "" {
		t.Fatalf("窗口开着时不应重复弹桌面通知：%q %v", got, err)
	}
	if _, err := h.callHost(r, "unknown.method", "", nil); err == nil {
		t.Fatal("未知方法应报错")
	}
}

func TestHotkeyCallDeliversEvents(t *testing.T) {
	c := &Core{}
	c.hk.core = c
	c.hk.actions = map[string]*hotkeyAction{}
	h := &pluginHost{core: c, hotkeySubs: map[string]hotkeySub{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, cancel: cancel, out: make(chan delivery, 4), p: &installed{
		manifest: plugin.Manifest{ID: "test.hotkey"},
	}}
	r.p.run = r
	if _, err := h.callHost(r, "hotkey.subscribe", "", json.RawMessage(`{"action":"talk","description":"测试动作"}`)); err != nil {
		t.Fatal(err)
	}
	if sub := h.hotkeySubs["test.hotkey/talk"]; sub.proc != r {
		t.Fatal("没有记录热键订阅者")
	}
	if _, err := h.callHost(r, "hotkey.subscribe", "", json.RawMessage(`{"action":"other","description":"另一个"}`)); err == nil {
		t.Fatal("一个进程不应订阅多个热键动作")
	}
	if !h.sendHotkey("test.hotkey/talk", true) {
		t.Fatal("热键事件没有发出")
	}
	d := <-r.out
	if d.msg.Op != "hotkey" || !d.msg.Pressed || d.msg.ID != "talk" {
		t.Fatalf("热键事件不对：%+v", d.msg)
	}
	h.stopLocked(r.p)
	if _, ok := h.hotkeySubs["test.hotkey/talk"]; ok {
		t.Fatal("停用插件后仍保留热键订阅者")
	}
}

type capRecorder struct {
	stop chan struct{}
	done chan struct{}
}

func (r *capRecorder) Record(device string, rate int, onData func([]byte)) (func() error, error) {
	r.stop, r.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(r.done)
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		buf := make([]byte, rate/50*2)
		for {
			onData(buf)
			select {
			case <-r.stop:
				return
			case <-t.C:
			}
		}
	}()
	return func() error { close(r.stop); <-r.done; return nil }, nil
}
func (r *capRecorder) Microphones() ([]audio.Device, error) {
	return []audio.Device{{ID: "mic", Name: "测试麦克风", Default: true}}, nil
}
func (r *capRecorder) Close() {}

func TestMicrophoneCallStreamsFrames(t *testing.T) {
	rec := &capRecorder{}
	h := &pluginHost{core: &Core{recorder: rec}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, out: make(chan delivery, 8), p: &installed{}}
	r.p.run = r
	if _, err := h.callHost(r, "microphone.list", "", nil); err != nil {
		t.Fatal(err)
	}
	started, err := h.startMicrophone(r, json.RawMessage(`{"device":"","rate":16000}`))
	if err != nil {
		t.Fatal(err)
	}
	if started == nil {
		t.Fatal("没有返回流信息")
	}
	got := false
	for end := time.Now().Add(time.Second); time.Now().Before(end) && !got; {
		select {
		case d := <-r.out:
			if d.msg.Op == "audio" && d.msg.ID == "microphone" {
				var b64 string
				if json.Unmarshal(d.msg.Value, &b64) != nil || len(b64) == 0 {
					t.Fatalf("音频帧无效：%s", d.msg.Value)
				}
				got = true
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !got {
		t.Fatal("没有收到音频帧")
	}
	if _, err := h.callHost(r, "microphone.stop", "", nil); err != nil {
		t.Fatal(err)
	}
}

func TestHotkeyCallStatus(t *testing.T) {
	noPortal(t)
	c, _ := newCore(t)
	defer c.Close()
	c.Start()
	h := c.plugins
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, cancel: cancel, out: make(chan delivery, 4), p: &installed{
		manifest: plugin.Manifest{ID: "test.plugin"},
	}}
	r.p.run = r
	if _, err := h.callHost(r, "hotkey.subscribe", "", json.RawMessage(`{"action":"talk","description":"测试动作"}`)); err != nil {
		t.Fatal(err)
	}
	if got, err := h.callHost(r, "hotkey.status", "", json.RawMessage(`{"action":"talk"}`)); err != nil || got.(HotkeyState).Active {
		t.Fatalf("热键状态不对：%+v %v", got, err)
	}
	if _, err := h.callHost(r, "hotkey.enable", "", json.RawMessage(`{"action":"talk","enabled":false}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.callHost(r, "hotkey.configure", "", json.RawMessage(`{"action":"talk"}`)); err == nil {
		t.Fatal("没有启用热键时不应弹出改键")
	}
}
