// Package pipeline 执行调用方为本次会话选定的一路声音、一次处理和一组去向。
// 模型会话由 engine 管理。自行组合时用 StartPlan，旧的 Listen / Speak 入口见 Start。
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// Plan 只使用这里传入的能力。作用域由调用方绑定的输入、输出和 ctx 决定。
// 同时要声音和字幕也只运行一次处理。默认不重连，不重放已经送过的输入。
type Plan struct {
	Input     Input
	Process   Process
	Outputs   []Output
	Reconnect bool // 仅实时输入，模型就绪后断开时重连
	Status    func(Status)
}

var ErrNoOutput = errors.New("请至少选择一个输出")

type destination struct {
	want routing.Content
	role string
	sink contract.Sink
}

// Pipeline 是一次运行。Stop 或取消父 ctx 会释放全部资源，Wait 返回结束原因。
type Pipeline struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	err    error

	process             Process
	realtime, reconnect bool
	inRate, outRate     int
	frames              <-chan contract.Frame
	want                routing.Content
	outputs             []destination

	devices       []Device
	audioKick     chan struct{}
	audioErr      error
	audioDeadline <-chan time.Time

	// 状态和旧入口的配对节点输出。只有显式传给 Start 的回调能连接节点。
	cfg           Config
	cb            Callbacks
	model         Model
	profile       string
	mu            sync.Mutex
	state, detail string
	peers         map[string]*peerOut
	closed        bool
	allPeersDown  chan string
}

// StartPlan 在返回前打开各端，失败时回收已经打开的资源。
func StartPlan(ctx context.Context, plan Plan) (*Pipeline, error) {
	p := &Pipeline{cb: Callbacks{Status: plan.Status}}
	for _, o := range plan.Outputs {
		p.cfg.Audio = p.cfg.Audio || o.Want == routing.Voice
		p.cfg.Captions = p.cfg.Captions || o.Want == routing.Captions
	}
	return p.start(ctx, plan)
}

func (p *Pipeline) start(ctx context.Context, plan Plan) (*Pipeline, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if len(plan.Outputs) == 0 {
		return nil, ErrNoOutput
	}
	for _, o := range plan.Outputs {
		if o.Open == nil || o.Want != routing.Voice && o.Want != routing.Captions {
			return nil, errors.New("pipeline: expected a voice or caption output")
		}
		if o.Role != "" && (o.Want != routing.Captions || o.Role != contract.CaptionSource && o.Role != contract.CaptionTarget) {
			return nil, fmt.Errorf("pipeline: invalid caption role %q", o.Role)
		}
		p.want |= o.Want
	}
	if plan.Input.Open == nil {
		return nil, errors.New("pipeline: missing input")
	}
	p.process, p.realtime, p.reconnect = plan.Process, plan.Input.Realtime, plan.Reconnect
	if p.reconnect && (!p.realtime || p.process.Open == nil) {
		return nil, errors.New("pipeline: only live model sessions can reconnect")
	}

	p.ctx, p.cancel = context.WithCancel(ctx)
	p.done = make(chan struct{})
	p.audioKick = make(chan struct{}, 1)
	p.peers = make(map[string]*peerOut)
	p.allPeersDown = make(chan string, 1)
	s, err := p.open()
	if err != nil {
		p.cancel()
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			if s != nil {
				discardSession(s)
			}
			p.close()
		}
	}()
	for _, o := range plan.Outputs {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		var rate int
		if o.Want == routing.Voice {
			rate = p.outRate
		}
		sink, d, err := o.Open(rate)
		if err != nil {
			return nil, err
		}
		p.watch(d)
		if sink == nil {
			return nil, errors.New("pipeline: missing output sink")
		}
		p.outputs = append(p.outputs, destination{o.Want, o.Role, sink})
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	frames, d, err := plan.Input.Open(p.ctx, p.inRate)
	if err != nil {
		return nil, err
	}
	p.watch(d)
	if frames == nil {
		return nil, errors.New("pipeline: missing input frames")
	}
	p.frames = frames
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	for _, id := range p.cfg.Peers {
		if err := p.AddPeer(id); err != nil {
			return nil, err
		}
	}
	started = true
	go p.run(s)
	return p, nil
}

func (p *Pipeline) open() (*engine.Session, error) {
	if err := context.Cause(p.ctx); err != nil {
		return nil, err
	}
	if p.process.Open == nil {
		if !validRate(p.process.directRate) || p.want != routing.Voice {
			return nil, errors.New("pipeline: direct audio requires a valid rate and voice outputs")
		}
		p.inRate, p.outRate = p.process.directRate, p.process.directRate
		return nil, nil
	}
	s, err := p.process.Open(p.ctx, p.want, !p.realtime)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("pipeline: missing model session")
	}
	spec, _ := s.Spec()
	voice := p.want&routing.Voice != 0
	if err := checkPCM(spec, voice); err != nil {
		discardSession(s)
		return nil, err
	}
	if s.Info().Mode != contract.Duplex {
		discardSession(s)
		return nil, errors.New("pipeline: expected a duplex session")
	}
	out := 0
	if voice {
		out = spec.AudioOut.Rate
	}
	if p.inRate == 0 {
		p.inRate, p.outRate = spec.AudioIn.Rate, out
		if p.model.Name == "" {
			info := s.Info()
			p.model = Model{Name: info.Profile, Channel: info.Driver, Title: info.Profile}
		}
	} else if spec.AudioIn.Rate != p.inRate || out != p.outRate {
		discardSession(s)
		return nil, errors.New("pipeline: model audio format changed")
	}
	return s, nil
}

// Done 在模型、采集和所有去向完成收尾后关闭。
func (p *Pipeline) Done() <-chan struct{} { return p.done }

// Wait 等待自然结束或失败。
func (p *Pipeline) Wait() error { <-p.done; return p.err }

// Stop 立即取消并等待收尾，幂等。
func (p *Pipeline) Stop() { p.cancel(); <-p.done }

func (p *Pipeline) close() {
	p.cancel()
	p.stopPeers()
	for i := len(p.devices) - 1; i >= 0; i-- {
		p.devices[i].Close()
	}
	close(p.done)
}

func (p *Pipeline) deliver(f contract.Frame) error {
	var want routing.Content
	var c contract.Caption
	switch {
	case pcmFrame(f):
		want = routing.Voice
	case p.want&routing.Captions != 0 && f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
		want = routing.Captions
		if json.Unmarshal(f.Data, &c) != nil || c.ID == "" || c.Role != contract.CaptionSource && c.Role != contract.CaptionTarget {
			return errors.New("pipeline: invalid caption")
		}
	default:
		return fmt.Errorf("pipeline: unsupported %s frame %q", f.Kind, f.Codec)
	}
	for _, o := range p.outputs {
		if o.want == want && (o.role == "" || o.role == c.Role) {
			if err := context.Cause(p.ctx); err != nil {
				return err
			}
			if err := o.sink.Put(p.ctx, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// 设备中断太久就停止，避免一直空跑并消耗模型额度。
var audioGiveUp = 30 * time.Second

func (p *Pipeline) watch(d Device) {
	if d != nil {
		p.devices = append(p.devices, d)
		d.OnHealth(func() {
			select {
			case p.audioKick <- struct{}{}:
			default:
			}
		})
	}
}

func (p *Pipeline) checkAudio(ready bool) {
	var err error
	for _, d := range p.devices {
		if err = d.Health(); err != nil {
			break
		}
	}
	switch {
	case err != nil && p.audioErr == nil:
		p.audioErr = err
		p.audioDeadline = time.After(audioGiveUp)
		p.status(StateReconnecting, "音频服务中断，正在恢复："+err.Error())
	case err == nil && p.audioErr != nil:
		p.audioErr, p.audioDeadline = nil, nil
		if ready {
			p.status(StateRunning, "")
		}
	}
}

func (p *Pipeline) errAudioLost() error {
	return fmt.Errorf("音频服务中断超过 %d 秒仍未恢复，流水线已停止：%w", int(audioGiveUp/time.Second), p.audioErr)
}
