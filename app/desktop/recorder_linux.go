package desktop

import (
	"fmt"
	"sync"

	"github.com/w23x0/Vox/app/audio"
)

// pulseRecorder 经音频服务器（PipeWire 的 pipewire-pulse 或 PulseAudio）录系统默认输入设备。
// 第一次录音时才连音频服务器，之后一直连着（断了 audio 包会在后台重连）。
type pulseRecorder struct {
	mu  sync.Mutex
	sys *audio.System
}

func newRecorder() Recorder { return &pulseRecorder{} }

func (r *pulseRecorder) Record(rate int, onData func([]byte)) (func() error, error) {
	r.mu.Lock()
	if r.sys == nil {
		r.sys = audio.OpenBackground()
	}
	sys := r.sys
	r.mu.Unlock()
	if err := sys.Status(); err != nil {
		return nil, fmt.Errorf("没有连上音频服务（PipeWire / PulseAudio），没法录音：%v", err)
	}
	c, err := sys.CaptureDevice("", rate, onData)
	if err != nil {
		return nil, fmt.Errorf("打不开麦克风：%v", err)
	}
	return func() error {
		herr := c.Health()
		c.Close()
		return herr
	}, nil
}

func (r *pulseRecorder) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sys != nil {
		r.sys.Close()
		r.sys = nil
	}
}
