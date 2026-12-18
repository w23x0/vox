package desktop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/plugin"
)

func TestCapabilityRequiresDeclaration(t *testing.T) {
	h := &pluginHost{core: &Core{}}
	r := &process{p: &installed{}}
	params := json.RawMessage(`{"summary":"标题","body":"内容"}`)
	if _, err := h.callCapability(r, "notify.show", params); err == nil || !strings.Contains(err.Error(), "没有声明") {
		t.Fatalf("未声明能力应被拒绝，实际 %v", err)
	}
	r.p.manifest.Capabilities = []string{"notify"}
	if _, err := h.callCapability(r, "notify.show", params); err == nil || !strings.Contains(err.Error(), "授权") {
		t.Fatalf("未授权能力应被拒绝，实际 %v", err)
	}
	r.p.config.Capabilities = []string{"notify"}
	var got string
	h.core.notify = func(summary, body string) { got = summary + "：" + body }
	if _, err := h.callCapability(r, "notify.show", params); err != nil {
		t.Fatal(err)
	}
	if got != "标题：内容" {
		t.Fatalf("通知内容不对：%q", got)
	}
	called := false
	h.core.windowOpen.Store(true)
	h.core.notify = func(string, string) { called = true }
	if _, err := h.callCapability(r, "notify.show", params); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("窗口开着时不应重复弹桌面通知")
	}
	h.core.windowOpen.Store(false)
	if _, err := h.callCapability(r, "unknown.method", nil); err == nil {
		t.Fatal("未知能力应报错")
	}
	if _, err := h.callCapability(r, "output.copy", json.RawMessage(`{"text":"x"}`)); err == nil || !strings.Contains(err.Error(), "没有声明") {
		t.Fatalf("未声明 output 应被拒绝，实际 %v", err)
	}
}

func TestHotkeyCapabilityDeliversEvents(t *testing.T) {
	c := &Core{}
	c.hk.core = c
	c.hk.actions = map[string]*hotkeyAction{}
	h := &pluginHost{core: c, hotkeySubs: map[string]hotkeySub{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, cancel: cancel, out: make(chan delivery, 4), p: &installed{
		manifest: plugin.Manifest{ID: "test.hotkey", Capabilities: []string{"hotkey"}},
		config:   pluginConfig{Capabilities: []string{"hotkey"}},
	}}
	r.p.run = r
	if _, err := h.callCapability(r, "hotkey.subscribe", json.RawMessage(`{"action":"talk","description":"测试动作"}`)); err != nil {
		t.Fatal(err)
	}
	if sub := h.hotkeySubs["test.hotkey/talk"]; sub.proc != r {
		t.Fatal("没有记录热键订阅者")
	}
	if _, err := h.callCapability(r, "hotkey.subscribe", json.RawMessage(`{"action":"other","description":"另一个"}`)); err == nil {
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

func TestManifestCapabilities(t *testing.T) {
	m := plugin.Manifest{Version: plugin.Version, ID: "x", Name: "测试", Views: []plugin.View{{ID: "v", Name: "页", Accepts: []string{"text"}}}}
	m.Capabilities = []string{"notify"}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	m.Capabilities = []string{"notify", "notify"}
	if err := m.Validate(); err == nil {
		t.Fatal("重复能力应被拒绝")
	}
	m.Capabilities = []string{"admin"}
	if err := m.Validate(); err == nil {
		t.Fatal("未知能力应被拒绝")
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

func TestMicrophoneCapabilityStreamsFrames(t *testing.T) {
	rec := &capRecorder{}
	h := &pluginHost{core: &Core{recorder: rec}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, out: make(chan delivery, 8), p: &installed{manifest: plugin.Manifest{Capabilities: []string{"microphone"}}, config: pluginConfig{Capabilities: []string{"microphone"}}}}
	r.p.run = r
	if _, err := h.callCapability(r, "microphone.list", nil); err != nil {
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
	if _, err := h.callCapability(r, "microphone.stop", nil); err != nil {
		t.Fatal(err)
	}
}

// 热键能力读插件声明的用法并调用宿主热键服务，不依赖旧核心的 dictate 状态。
func TestHotkeyCapabilityStatus(t *testing.T) {
	noPortal(t)
	c, _ := newCore(t)
	defer c.Close()
	c.Start()
	h := c.plugins
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &process{ctx: ctx, cancel: cancel, out: make(chan delivery, 4), p: &installed{
		manifest: plugin.Manifest{ID: "test.plugin", Capabilities: []string{"hotkey"}},
		config:   pluginConfig{Values: map[string]string{"hotkeyMode": "toggle"}, Capabilities: []string{"hotkey"}},
	}}
	r.p.run = r
	if _, err := h.callCapability(r, "hotkey.subscribe", json.RawMessage(`{"action":"talk","description":"测试动作"}`)); err != nil {
		t.Fatal(err)
	}
	got, err := h.callCapability(r, "hotkey.status", json.RawMessage(`{"action":"talk"}`))
	if err != nil {
		t.Fatal(err)
	}
	st := got.(pluginHotkeyStatus)
	if st.Mode != "toggle" {
		t.Fatalf("热键模式没有读插件设置：%+v", st)
	}
	if _, err := h.callCapability(r, "hotkey.enable", json.RawMessage(`{"action":"talk","enabled":false}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.callCapability(r, "hotkey.configure", json.RawMessage(`{"action":"talk"}`)); err == nil {
		t.Fatal("没有启用热键时不应弹出改键")
	}
}
