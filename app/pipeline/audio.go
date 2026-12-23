package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

func pcmFrame(f contract.Frame) bool {
	return f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16 && len(f.Data)%2 == 0
}

// Device 由流水线关闭。音频层自己恢复中断的设备，OnHealth 只通知状态变化。
type Device interface {
	Health() error
	OnHealth(func())
	Close()
}

// Input 只打开一次，提供指定采样率的单声道 PCM16。关闭帧通道表示输入结束，
// 取消 ctx 则立即停用本次输入。没有设备时可以返回 nil Device。
// Realtime 允许跟不上时丢旧音频，暂停时给实时模型补静音。
type Input struct {
	Open     func(ctx context.Context, rate int) (<-chan contract.Frame, Device, error)
	Realtime bool
}

// Frames 绑定调用方已经选定的一路声音。通道归调用方所有，允许背压。
// 插件宿主应在原流关闭或用户换来源时取消 StartPlan 的 ctx，不要按名字重新找流。
func Frames(rate int, frames <-chan contract.Frame) Input {
	return Input{Open: func(_ context.Context, want int) (<-chan contract.Frame, Device, error) {
		if rate != want {
			return nil, nil, fmt.Errorf("pipeline: input is %d Hz, need %d Hz", rate, want)
		}
		return frames, nil, nil
	}}
}

// Capture 把设备或插件的推送回调变成实时输入。回调不等消费者，也不持有调用方的缓冲区。
func Capture(open func(rate int, onData func([]byte)) (Device, error)) Input {
	return Input{Realtime: true, Open: func(ctx context.Context, rate int) (<-chan contract.Frame, Device, error) {
		if open == nil {
			return nil, nil, errors.New("pipeline: missing capture function")
		}
		q := queue.New(queue.Realtime, 64)
		d, err := open(rate, func(pcm []byte) {
			if len(pcm) != 0 && ctx.Err() == nil {
				_ = q.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: bytes.Clone(pcm)})
			}
		})
		if err != nil {
			return nil, nil, err
		}
		if d == nil {
			return nil, nil, errors.New("pipeline: capture returned no device")
		}
		return q.C(), d, nil
	}}
}

func Program(sys *audio.System, id string) Input {
	return Capture(func(rate int, onData func([]byte)) (Device, error) {
		if sys == nil || id == "" {
			return nil, errors.New("请先选择要抓的程序")
		}
		return sys.CaptureProgram(id, rate, onData)
	})
}

func Microphone(sys *audio.System, id string) Input {
	return Capture(func(rate int, onData func([]byte)) (Device, error) {
		if sys == nil {
			return nil, errors.New("无法打开麦克风")
		}
		return sys.CaptureDevice(id, rate, onData)
	})
}

// Output 只接收指定内容。Want 取 routing.Voice 或 routing.Captions，
// 后者可用 Role 限定原文或译文，空表示两者都要。Open 仅对声音传入采样率。
// 每个去向按顺序接收只读帧，Put 应尽快返回，出错则停止本次运行。
type Output struct {
	Want routing.Content
	Role string
	Open func(rate int) (contract.Sink, Device, error)
}

// To 把帧交给已有的接收端，例如调用方自己的 queue.Queue 或 hub.Hub。
func To(want routing.Content, sink contract.Sink) Output {
	return Output{Want: want, Open: func(int) (contract.Sink, Device, error) {
		return sink, nil, nil
	}}
}

// SinkFunc 让帧回调可以直接用作 contract.Sink。
type SinkFunc func(context.Context, contract.Frame) error

func (fn SinkFunc) Put(ctx context.Context, f contract.Frame) error { return fn(ctx, f) }

// Captions 逐条交付字幕快照，包含中间结果。
func Captions(role string, receive func(contract.Caption)) Output {
	if receive == nil {
		return Output{Want: routing.Captions}
	}
	o := To(routing.Captions, SinkFunc(func(_ context.Context, f contract.Frame) error {
		var c contract.Caption
		if err := json.Unmarshal(f.Data, &c); err != nil {
			return err
		}
		receive(c)
		return nil
	}))
	o.Role = role
	return o
}

// Player 是能接收 PCM16 的播放设备。
type Player interface {
	Device
	Write([]byte)
}

func Play(open func(rate int) (Player, error)) Output {
	return Output{Want: routing.Voice, Open: func(rate int) (contract.Sink, Device, error) {
		if open == nil {
			return nil, nil, errors.New("pipeline: missing player function")
		}
		p, err := open(rate)
		if err != nil {
			return nil, nil, err
		}
		if p == nil {
			return nil, nil, errors.New("pipeline: missing player")
		}
		return SinkFunc(func(_ context.Context, f contract.Frame) error {
			p.Write(f.Data)
			return nil
		}), p, nil
	}}
}

func Playback(sys *audio.System, id string) Output {
	return Play(func(rate int) (Player, error) {
		if sys == nil {
			return nil, errors.New("无法打开播放设备")
		}
		return sys.Play(id, rate, "Vox 声音输出")
	})
}

func VirtualMic(sys *audio.System) Output {
	return Play(func(rate int) (Player, error) {
		if sys == nil {
			return nil, errors.New("无法打开虚拟麦克风")
		}
		id, err := sys.VirtualMic()
		if err != nil {
			return nil, err
		}
		return sys.Play(id, rate, "Vox 声音输出 → 虚拟麦克风")
	})
}
