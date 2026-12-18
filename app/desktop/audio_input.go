package desktop

import (
	"errors"

	"github.com/w23x0/Vox/app/audio"
)

// Recorder 录输入设备的 16 位单声道 PCM。device 是 audio.Device.ID，空 = 系统默认输入设备。
// onData 在音频线程里调用，必须立即返回。stop 停止录音并报告录音过程中设备有没有出问题。
type Recorder interface {
	Record(device string, rate int, onData func([]byte)) (stop func() error, err error)
	Microphones() ([]audio.Device, error)
	Close()
}

// ErrMicrophoneGone：选的麦克风现在不在了。不悄悄换成系统默认设备，让用户自己选。
var ErrMicrophoneGone = errors.New("选的麦克风现在不在，请更换设备或使用系统默认输入")

// Microphones 是界面上选麦克风用的设备列表。
type Microphones struct {
	List  []audio.Device `json:"list"`
	Error string         `json:"error,omitempty"` // 列不出来的原因（音频服务没连上等）
}

// Microphones 列出现在能用的输入设备，供宿主和插件能力使用。
func (c *Core) Microphones() Microphones {
	list, err := c.recorder.Microphones()
	m := Microphones{List: list}
	if m.List == nil {
		m.List = []audio.Device{}
	}
	if err != nil {
		m.Error = err.Error()
	}
	return m
}
