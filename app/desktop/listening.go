package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

type listenAudio interface {
	Programs() ([]audio.Program, error)
	CaptureProgram(string, int, func([]byte)) (listenCapture, error)
	ListenPlayer(int) (listenPlayer, error)
}
type listenCapture interface {
	Close()
	Health() error
	OnHealth(func())
}
type listenPlayer interface {
	listenCapture
	Write([]byte)
}

type TranslationModel struct {
	Profile     string                 `json:"profile"`
	Label       string                 `json:"label"`
	Rate        int                    `json:"rate"`
	Playback    bool                   `json:"playback"`
	Ability     contract.LiveTranslate `json:"ability"`
	Unavailable string                 `json:"unavailable,omitempty"`
}

func listenPCM(f *contract.AudioFormat) bool {
	return f != nil && f.Rate >= 8000 && f.Rate <= 192000 && f.Codec == contract.CodecPCM16 && f.Channels == 1
}
func translationModel(profile, label, why string, spec *contract.Spec) (TranslationModel, bool) {
	if spec == nil || spec.LiveTranslate == nil || !slices.Contains(spec.Modes, contract.Duplex) || !listenPCM(spec.AudioIn) || !spec.LiveTranslate.CanSource("") {
		return TranslationModel{}, false
	}
	return TranslationModel{Profile: profile, Label: label, Rate: spec.AudioIn.Rate, Playback: listenPCM(spec.AudioOut), Ability: *spec.LiveTranslate, Unavailable: why}, true
}

type ListenOptions struct {
	Program  string `json:"program,omitempty"`
	Stream   uint64 `json:"stream,omitempty"`
	Profile  string `json:"profile"`
	Language string `json:"language"`
	Playback bool   `json:"playback"`
	Overlay  bool   `json:"overlay"`
}
type Listening struct {
	Options ListenOptions      `json:"options"`
	Active  bool               `json:"active"`
	Output  uint64             `json:"output"`
	Problem string             `json:"problem,omitempty"`
	Models  []TranslationModel `json:"models"`
}
type listener struct {
	mu     sync.Mutex
	active *listenJob
	state  Listening
}
type listenJob struct {
	ctx           context.Context
	stop          context.CancelCauseFunc
	done          chan struct{}
	frames        chan contract.Frame
	input, output *liveStream
	tap           *streamTap
	capture       listenCapture
	player        listenPlayer
	session       *engine.Session
}

func (c *Core) listeningCall(method string, params json.RawMessage) (any, error) {
	var o ListenOptions
	if method == "listen" {
		if err := decode(params, &o); err != nil {
			return nil, err
		}
	} else if err := decode(params, &struct{}{}); err != nil {
		return nil, err
	}
	switch method {
	case "programs":
		sys, ok := c.recorder.(listenAudio)
		if !ok {
			return nil, errors.New("当前平台不支持按程序抓音")
		}
		return sys.Programs()
	case "listen":
		if err := c.startListening(o); err != nil {
			return nil, err
		}
	case "stopListening":
		c.stopListening()
	}
	return c.listening(), nil
}

func (c *Core) listening() Listening {
	models := c.current().translations
	c.listen.mu.Lock()
	defer c.listen.mu.Unlock()
	state := c.listen.state
	state.Models = models
	return state
}
func (c *Core) stopListening() {
	l := &c.listen
	l.mu.Lock()
	j := l.active
	l.mu.Unlock()
	if j != nil {
		j.stop(context.Canceled)
		<-j.done
	}
}

func (c *Core) startListening(o ListenOptions) error {
	if (o.Program == "") == (o.Stream == 0) {
		return errors.New("请只选一路程序或插件声音")
	}
	o.Language = strings.ToLower(strings.TrimSpace(o.Language))
	if !plugin.Language(o.Language) || o.Language == "" {
		return errors.New("请填写目标语种")
	}
	c.current()
	pi, ok := c.tenant.Profile(o.Profile)
	if !ok || pi.Route != nil {
		return errors.New("请先配置可用的本机实时翻译模型和密钥")
	}
	m, ok := translationModel(o.Profile, "", "", pi.Spec)
	if !ok || !m.Ability.CanTarget(o.Language, !o.Playback) {
		return errors.New("模型不支持所选语种或输出方式")
	}
	sys, hasAudio := c.recorder.(listenAudio)
	if o.Playback && (!hasAudio || !m.Playback) {
		return errors.New("无法播放这个模型的译音")
	}
	l := &c.listen
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.closing.Load() || l.active != nil {
		return errors.New("请先停止正在进行的翻译")
	}
	ctx, stop := context.WithCancelCause(c.ctx)
	j := &listenJob{ctx: ctx, stop: stop, frames: make(chan contract.Frame, 100), done: make(chan struct{})}
	started := false
	defer func() {
		if !started {
			j.cleanup(c.plugins)
		}
	}()
	name := o.Program
	source := routing.Source{}
	if o.Stream != 0 {
		h := c.plugins
		h.mu.Lock()
		s := h.streams[o.Stream]
		if s == nil || s.Kind != "voice" || s.Rate != m.Rate {
			h.mu.Unlock()
			return fmt.Errorf("请提供采样率为 %d Hz 的插件声音", m.Rate)
		}
		name, source = s.Name, s.source
		j.input = s
		j.tap = &streamTap{data: j.frames, stop: stop}
		s.readers[j.tap] = true
		h.mu.Unlock()
	} else {
		if !hasAudio {
			return errors.New("不支持按程序抓音")
		}
		capture, err := sys.CaptureProgram(o.Program, m.Rate, func(data []byte) {
			if len(data) == 0 || ctx.Err() != nil {
				return
			}
			f := contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: bytes.Clone(data)}
			select {
			case j.frames <- f:
			default:
				stop(errors.New("声音处理跟不上，翻译已停止"))
			}
		})
		if err != nil {
			return fmt.Errorf("抓取程序声音失败，请确认程序正在发声。%w", err)
		}
		j.capture = capture
		j.watch(capture, "程序声音中断，请重新选择来源")
	}
	if o.Playback {
		player, err := sys.ListenPlayer(pi.Spec.AudioOut.Rate)
		if err != nil {
			return errors.New("无法打开系统默认播放设备")
		}
		j.player = player
		j.watch(player, "播放设备已断开")
	}
	params := map[string]string{"target_language": o.Language}
	if !o.Playback && m.Ability.TextOnly {
		params["modality"] = "text"
	}
	raw, _ := json.Marshal(params)
	s, err := c.tenant.Open(ctx, engine.OpenOptions{Profile: o.Profile, Mode: contract.Duplex, Params: raw, ReliableAudio: true})
	if err != nil {
		return errors.New("无法建立实时翻译会话，请检查模型设置")
	}
	j.session = s
	spec, ok := s.Spec()
	if !ok || s.Info().Via != "" || !listenPCM(spec.AudioIn) || spec.AudioIn.Rate != m.Rate || !spec.LiveTranslate.CanTarget(o.Language, !o.Playback) || o.Playback && (!listenPCM(spec.AudioOut) || spec.AudioOut.Rate != pi.Spec.AudioOut.Rate) {
		return errors.New("模型配置已改变，请重新选择")
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	h := c.plugins
	h.mu.Lock()
	j.output = h.openStream(StreamInfo{Name: name + " · 译文", Language: o.Language, Kind: "captions", Session: source.Session, Source: source.Origin}, source)
	if o.Overlay {
		h.overlay = j.output.ID
	}
	h.mu.Unlock()
	l.active = j
	l.state = Listening{Active: true, Options: o, Output: j.output.ID}
	started = true
	go c.runListening(j)
	return nil
}

func (j *listenJob) watch(device listenCapture, problem string) {
	check := func() {
		if device.Health() != nil {
			j.stop(errors.New(problem))
		}
	}
	device.OnHealth(check)
	check()
}

func (j *listenJob) cleanup(h *pluginHost) {
	j.stop(context.Canceled)
	h.mu.Lock()
	if j.input != nil {
		delete(j.input.readers, j.tap)
	}
	if j.output != nil {
		h.closeStream(j.output)
	}
	h.mu.Unlock()
	if j.session != nil {
		j.session.Cancel()
	}
	if j.capture != nil {
		j.capture.Close()
	}
	if j.player != nil {
		j.player.Close()
	}
}

func (c *Core) runListening(j *listenJob) {
	c.emit("listening", c.listening())
	err := j.run(c.plugins)
	if j.ctx.Err() != nil {
		err = context.Cause(j.ctx)
	}
	j.cleanup(c.plugins)
	<-j.session.Done()
	c.listen.mu.Lock()
	c.listen.active = nil
	state := &c.listen.state
	state.Active, state.Output = false, 0
	if err != nil && !errors.Is(err, context.Canceled) {
		state.Problem = err.Error()
	}
	c.listen.mu.Unlock()
	close(j.done)
	c.emit("listening", c.listening())
}

func (j *listenJob) run(h *pluginHost) error {
	s := j.session
	sub := s.Subscribe(queue.Reliable, 128, contract.KindAudio, contract.KindText)
	defer sub.Close()
	s.Start()
	for {
		select {
		case <-j.ctx.Done():
			return context.Cause(j.ctx)
		case f, ok := <-j.frames:
			if !ok {
				return errors.New("输入已经停止")
			}
			if err := s.Send(s.Context(), f); err != nil {
				return errors.New("模型已停止接收声音")
			}
		case f, ok := <-sub.C():
			if !ok {
				<-s.Done()
				if s.Err() != nil || sub.Err() != nil {
					return errors.New("实时翻译中断，请检查渠道、额度和网络")
				}
				return nil
			}
			switch f.Codec {
			case contract.CodecCaption:
				var cap contract.Caption
				if json.Unmarshal(f.Data, &cap) != nil || cap.ID == "" {
					return errors.New("服务返回了无效字幕")
				}
				if cap.Role != contract.CaptionTarget {
					continue
				}
				h.mu.Lock()
				if j.ctx.Err() == nil {
					h.publish(j.output, f)
				}
				h.mu.Unlock()
			case contract.CodecPCM16:
				if j.player != nil {
					j.player.Write(f.Data)
				}
			}
		}
	}
}
