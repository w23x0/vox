package desktop

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// programAudio 是能按程序抓音的录音设备。
type programAudio interface {
	Programs() ([]audio.Program, error)
	CaptureProgram(string, int, func([]byte)) (pipeline.Device, error)
}

// Programs 列出正在出声的程序。
func (c *Core) Programs() ([]audio.Program, error) {
	sys, ok := c.recorder.(programAudio)
	if !ok {
		return nil, errors.New("当前平台不支持按程序抓音")
	}
	return sys.Programs()
}

// sourceKey 相同的采集只开一份。program 为空是麦克风。
type sourceKey struct {
	program string
	rate    int
}

type audioSource struct {
	stream *liveStream
	stop   func() error
}

// openSource 打开或沿用一路采集。调用方持有 routes.mu，没人用时由 releaseUnused 关掉。
// 麦克风可以被选作别处的来源；程序的原声只供本机翻译，不出现在来源列表里。
func (c *Core) openSource(key sourceKey) (*audioSource, error) {
	if c.closing.Load() {
		return nil, errors.New("Vox 正在退出")
	}
	h := c.plugins
	if src := c.routes.sources[key]; src != nil {
		h.mu.Lock()
		closed := src.stream.closed
		h.mu.Unlock()
		if !closed {
			return src, nil
		}
		c.closeSource(key) // 设备断过，重新打开
	}
	meta := StreamInfo{Name: key.program, Kind: "voice", Rate: key.rate}
	if key.program == "" {
		meta.Name, meta.Microphone = "麦克风", true
	}
	h.mu.Lock()
	src := &audioSource{stream: h.newStream(meta, routing.Source{})}
	src.stream.hold = key.program != ""
	h.mu.Unlock()
	put := func(data []byte) {
		if len(data) == 0 {
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.publish(src.stream, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: bytes.Clone(data)})
	}
	if key.program == "" {
		var err error
		if src.stop, err = c.recorder.Record("", key.rate, put); err != nil {
			return nil, err
		}
	} else {
		sys, ok := c.recorder.(programAudio)
		if !ok {
			return nil, errors.New("当前平台不支持按程序抓音")
		}
		device, err := sys.CaptureProgram(key.program, key.rate, put)
		if err != nil {
			return nil, fmt.Errorf("抓取程序声音失败，请确认程序正在发声。%w", err)
		}
		src.stop = func() error {
			device.Close()
			return nil
		}
		check := func() {
			if device.Health() != nil {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.endStream(src.stream, errors.New("程序声音中断，请重新选择来源"))
			}
		}
		device.OnHealth(check)
		check()
	}
	if key.program == "" {
		h.mu.Lock()
		h.expose(src.stream)
		h.mu.Unlock()
	}
	if c.routes.sources == nil {
		c.routes.sources = map[sourceKey]*audioSource{}
	}
	c.routes.sources[key] = src
	return src, nil
}

func (c *Core) closeSource(key sourceKey) {
	src := c.routes.sources[key]
	delete(c.routes.sources, key)
	h := c.plugins
	h.mu.Lock()
	h.closeStream(src.stream)
	h.mu.Unlock()
	_ = src.stop()
}
