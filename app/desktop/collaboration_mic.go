package desktop

import (
	"bytes"
	"errors"
	"sync"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// 协作采集单独启停，不借用按键听写的录音，也不随插件或游戏的静音状态改变。
// 打开只提供本机输入。授权输出另行选择，每次重新开启都换一个来源编号。
type collaborationMic struct {
	mu     sync.Mutex
	stop   func() error
	source *liveStream
}

func (c *Core) setCollaborationMic(enabled bool) error {
	m := &c.mic
	m.mu.Lock()
	defer m.mu.Unlock()
	if enabled == (m.stop != nil) {
		return nil
	}
	h := c.plugins
	if !enabled {
		h.mu.Lock()
		h.closeStream(m.source)
		h.mu.Unlock()
		stop := m.stop
		m.stop = nil
		m.source = nil
		return stop()
	}
	if c.closing.Load() {
		return errors.New("Vox 正在退出")
	}
	st, err := c.settings.get()
	if err != nil {
		return err
	}
	const rate = 16000
	var source *liveStream
	stop, err := c.recorder.Record(st.Microphone, rate, func(b []byte) {
		if len(b) == 0 {
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if source == nil || h.streams[source.ID] != source {
			return
		}
		h.publish(source, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: bytes.Clone(b)})
	})
	if err != nil {
		return err
	}
	h.mu.Lock()
	source = h.openStream(StreamInfo{Kind: "voice", Name: "Vox 协作麦克风", Rate: rate}, routing.Source{Origin: "desktop"})
	h.mu.Unlock()
	m.stop = stop
	m.source = source
	return nil
}

// MicrophoneOn 根据来源归属判断，插件不能冒用显示名称触发此状态。
func (w Workspace) MicrophoneOn() bool {
	for _, s := range w.Streams {
		if s.Provider == "" && s.Kind == "voice" {
			return true
		}
	}
	return false
}
