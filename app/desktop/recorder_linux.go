package desktop

import (
	"fmt"
	"slices"
	"sync"

	"github.com/w23x0/Vox/app/audio"
)

// pulseRecorder 经音频服务器（PipeWire 的 pipewire-pulse 或 PulseAudio）录音。
// 第一次录音或列设备时才连音频服务器，之后一直连着（断了 audio 包会在后台重连）。
type pulseRecorder struct {
	mu  sync.Mutex
	sys *audio.System
}

func newRecorder() Recorder { return &pulseRecorder{} }

func (r *pulseRecorder) system() (*audio.System, error) {
	r.mu.Lock()
	if r.sys == nil {
		r.sys = audio.OpenBackground()
	}
	sys := r.sys
	r.mu.Unlock()
	if err := sys.Status(); err != nil {
		return nil, fmt.Errorf("没有连上音频服务（PipeWire / PulseAudio），没法录音：%v", err)
	}
	return sys, nil
}

func (r *pulseRecorder) Microphones() ([]audio.Device, error) {
	sys, err := r.system()
	if err != nil {
		return nil, err
	}
	return sys.Microphones()
}

func (r *pulseRecorder) Record(device string, rate int, onData func([]byte)) (func() error, error) {
	sys, err := r.system()
	if err != nil {
		return nil, err
	}
	if device != "" {
		// 选的设备不在了（拔掉、改名）时如实报，不悄悄改录系统默认设备。
		if list, err := sys.Microphones(); err == nil && !slices.ContainsFunc(list, func(d audio.Device) bool { return d.ID == device }) {
			return nil, fmt.Errorf("%w：%s", ErrMicrophoneGone, device)
		}
	}
	c, err := sys.CaptureDevice(device, rate, onData)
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

func (r *pulseRecorder) Programs() ([]audio.Program, error) {
	sys, err := r.system()
	if err != nil {
		return nil, err
	}
	return sys.Programs()
}

func (r *pulseRecorder) CaptureProgram(id string, rate int, data func([]byte)) (listenCapture, error) {
	sys, err := r.system()
	if err != nil {
		return nil, err
	}
	return sys.CaptureProgram(id, rate, data)
}

func (r *pulseRecorder) ListenPlayer(rate int) (listenPlayer, error) {
	sys, err := r.system()
	if err != nil {
		return nil, err
	}
	return sys.Play("", rate, "Vox 译音")
}
