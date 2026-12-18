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
	var got string
	h.core.notify = func(summary, body string) { got = summary + "：" + body }
	if _, err := h.callCapability(r, "notify.show", params); err != nil {
		t.Fatal(err)
	}
	if got != "标题：内容" {
		t.Fatalf("通知内容不对：%q", got)
	}
	if _, err := h.callCapability(r, "unknown.method", nil); err == nil {
		t.Fatal("未知能力应报错")
	}
	if _, err := h.callCapability(r, "output.copy", json.RawMessage(`{"text":"x"}`)); err == nil || !strings.Contains(err.Error(), "没有声明") {
		t.Fatalf("未声明 output 应被拒绝，实际 %v", err)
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
	r := &process{ctx: ctx, out: make(chan delivery, 8), p: &installed{manifest: plugin.Manifest{Capabilities: []string{"microphone"}}}}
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
