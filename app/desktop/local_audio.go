package desktop

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

type listenAudio interface {
	Programs() ([]audio.Program, error)
	CaptureProgram(string, int, func([]byte)) (listenCapture, error)
	ListenPlayer(int) (listenPlayer, error)
}
type listenCapture = pipeline.Device
type listenPlayer = pipeline.Player

func watchDevice(device listenCapture, problem string, fail func(error)) {
	check := func() {
		if device.Health() != nil {
			fail(errors.New(problem))
		}
	}
	device.OnHealth(check)
	check()
}

// 采集只由本机明确开启。空 program 是独立启停的协作麦克风。
// 程序声音按所选程序与采样率共享，只供本次本机处理，不开放原声绑定。
type captureKey struct {
	program string
	rate    int
}
type audioSources struct {
	mu     sync.Mutex
	active map[captureKey]*audioSource
}
type audioSource struct {
	key    captureKey
	stream *liveStream
	stop   func() error
	users  int

	// 设备打开期间也可能同步回调。首个处理接入前只暂存这些帧，受 h.mu 保护。
	started bool
	pending []contract.Frame
}

func (c *Core) acquireAudio(key captureKey) (*audioSource, error) {
	a := &c.sources
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.closing.Load() {
		return nil, errors.New("Vox 正在退出")
	}
	if src := a.active[key]; src != nil {
		if key.program != "" {
			src.users++
		}
		return src, nil
	}

	meta := StreamInfo{Name: key.program, Kind: "voice", Rate: key.rate}
	if key.program == "" {
		meta.Name, meta.Microphone = "Vox 协作麦克风", true
	}
	h := c.plugins
	h.mu.Lock()
	src := &audioSource{key: key, users: 1, stream: h.newStream(meta, routing.Source{})}
	h.mu.Unlock()
	put := func(data []byte) {
		if len(data) == 0 {
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if src.stream.closed {
			return
		}
		f := contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: bytes.Clone(data)}
		if src.started {
			h.publish(src.stream, f)
		} else if len(src.pending) < 100 {
			src.pending = append(src.pending, f)
		} else {
			h.endStream(src.stream, errors.New("采集启动时积压的声音过多"))
		}
	}
	if meta.Microphone {
		st, err := c.settings.get()
		if err != nil {
			return nil, err
		}
		src.stop, err = c.recorder.Record(st.Microphone, key.rate, put)
		if err != nil {
			return nil, err
		}
	} else {
		sys, ok := c.recorder.(listenAudio)
		if !ok {
			return nil, errors.New("不支持按程序抓音")
		}
		device, err := sys.CaptureProgram(key.program, key.rate, put)
		if err != nil {
			return nil, fmt.Errorf("抓取程序声音失败，请确认程序正在发声。%w", err)
		}
		src.stop = func() error {
			device.Close()
			return nil
		}
		watchDevice(device, "程序声音中断，请重新选择来源", func(err error) {
			h.mu.Lock()
			h.endStream(src.stream, err)
			h.mu.Unlock()
		})
	}
	h.mu.Lock()
	if src.stream.closed || c.closing.Load() {
		h.mu.Unlock()
		src.stop()
		return nil, errors.New("采集已经停止")
	}
	if meta.Microphone {
		h.expose(src.stream)
		src.start(h)
	}
	h.mu.Unlock()
	if a.active == nil {
		a.active = make(map[captureKey]*audioSource)
	}
	a.active[key] = src
	return src, nil
}

func (src *audioSource) start(h *pluginHost) {
	src.started = true
	for _, f := range src.pending {
		h.publish(src.stream, f)
	}
	src.pending = nil
}

func (c *Core) releaseAudio(key captureKey) error {
	a := &c.sources
	a.mu.Lock()
	defer a.mu.Unlock()
	src := a.active[key]
	if src == nil {
		return nil
	}
	src.users--
	if src.users != 0 {
		return nil
	}
	delete(a.active, key)
	h := c.plugins
	h.mu.Lock()
	h.closeStream(src.stream)
	h.mu.Unlock()
	return src.stop()
}

// processAudio 把所选设备或已有流接入本机处理。已有流由原提供方持有，
// 只有请求自己取得的采集才随请求释放。
func (c *Core) processAudio(program string, stream uint64, rate int, t localTransform) (*localResult, error) {
	var src *audioSource
	if program != "" {
		var err error
		src, err = c.acquireAudio(captureKey{program: program, rate: rate})
		if err != nil {
			return nil, err
		}
	}
	h := c.plugins
	h.mu.Lock()
	input := h.streams[stream]
	if src != nil {
		input = src.stream
	}
	var result *localResult
	var err error
	if input == nil || input.Kind != "voice" || input.Rate != rate {
		err = fmt.Errorf("请提供采样率为 %d Hz 的声音", rate)
	} else {
		// 自动识别源语种的转换也按输入的实际语种选路，指定过的语种不能改。
		if t.model.Input.Language == "" {
			t.model.Input.Language = input.Language
		}
		result, err = h.resolve(input, t.model.Output, t)
	}
	if err == nil && src != nil {
		src.start(h)
		result.releaseSource = func() { c.releaseAudio(src.key) }
	}
	h.mu.Unlock()
	if err != nil {
		if src != nil {
			c.releaseAudio(src.key)
		}
		return nil, err
	}
	if err := result.start(); err != nil {
		return nil, err
	}
	return result, nil
}
