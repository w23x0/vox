package desktop

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

type TranslationModel struct {
	Profile     string                 `json:"profile"`
	Label       string                 `json:"label"`
	Rate        int                    `json:"rate"`
	Playback    bool                   `json:"playback"`
	Ability     contract.LiveTranslate `json:"ability"`
	Unavailable string                 `json:"unavailable,omitempty"`
}

func translationModel(profile, label, why string, spec *contract.Spec) (TranslationModel, bool) {
	if spec == nil || spec.LiveTranslate == nil || !slices.Contains(spec.Modes, contract.Duplex) || !pipeline.MonoPCM16(spec.AudioIn) || !spec.LiveTranslate.CanSource("") {
		return TranslationModel{}, false
	}
	return TranslationModel{Profile: profile, Label: label, Rate: spec.AudioIn.Rate, Playback: pipeline.MonoPCM16(spec.AudioOut), Ability: *spec.LiveTranslate, Unavailable: why}, true
}

// 同一个实时翻译模型可以按需要产出的类别打开。译音会让模型多生成声音，
// 只有需求确实要语音，或用户选择直接播放时才开启。
const (
	translateCaptions = "captions"
	translateVoice    = "voice"
	translatePlayback = "captions+playback"
)

// 只声明本次指定的直连模型和个人额度，不展开候选路线。
func (c *Core) translation(profile, language, variant string) (localTransform, error) {
	playback, spoken := variant == translatePlayback, variant != translateCaptions
	config := c.current()
	binding, ok := c.tenant.BindProfile(profile)
	if !ok {
		return localTransform{}, errors.New("请先配置可用的本机实时翻译模型和密钥")
	}
	pi := binding.Info()
	m, ok := translationModel(profile, "", "", pi.Spec)
	if !ok || !m.Ability.CanTarget(language, !spoken) {
		return localTransform{}, errors.New("模型不支持所选语种或输出方式")
	}
	sys, hasAudio := c.recorder.(listenAudio)
	if spoken && !m.Playback {
		return localTransform{}, errors.New("这个模型不能生成译音")
	}
	if playback && !hasAudio {
		return localTransform{}, errors.New("无法播放这个模型的译音")
	}
	captions := localTransform{
		model: routing.Model{At: localNode, Name: profile, Payment: routing.Own, Authorized: true, Available: true,
			Input: routing.Info{Kind: routing.Voice}, Output: routing.Info{Kind: routing.Captions, Language: language}},
		generation: binding.Generation(), current: func() bool { return c.built.Load() == config && binding.Valid() },
		name: "译文", autoSource: true, config: config, variant: translateCaptions, inputRate: m.Rate,
	}
	// 不能只出文字的模型总会生成译音，已经付过费的声音也可以直接供别的需求使用。
	audio := spoken || m.Playback && !m.Ability.TextOnly && m.Ability.CanTarget(language, false)
	var voice localTransform
	if audio {
		voice = captions
		voice.name, voice.variant, voice.rate = "译音", translateVoice, pi.Spec.AudioOut.Rate
		voice.model.Output.Kind = routing.Voice
	}
	transform := captions
	if variant == translateVoice {
		transform = voice
		transform.also = []localTransform{captions}
	} else {
		transform.variant = variant
		if audio {
			transform.also = []localTransform{voice}
		}
	}
	transform.open = func(ctx context.Context, input <-chan contract.Frame, emit func(contract.Frame) error) (localRun, error) {
		ctx, stop := context.WithCancelCause(ctx)
		var player listenPlayer
		if playback {
			var err error
			player, err = sys.ListenPlayer(pi.Spec.AudioOut.Rate)
			if err != nil {
				stop(err)
				return nil, errors.New("无法打开系统默认播放设备")
			}
			watchDevice(player, "播放设备已断开", stop)
		}
		cleanup := func() {
			stop(context.Canceled)
			if player != nil {
				player.Close()
			}
		}
		raw := pipeline.TranslationParams("", language, spoken, &m.Ability)
		// 与文件、设备输入共用同一套背压和收尾处理。宿主只开放本次获准的输出。
		deliver := pipeline.SinkFunc(func(_ context.Context, f contract.Frame) error {
			if len(f.Data) == 0 {
				return nil // 空的声音帧没有内容可交付，不能当成处理出错
			}
			return emit(f)
		})
		captions := pipeline.To(routing.Captions, deliver)
		captions.Role = contract.CaptionTarget
		plan := pipeline.Plan{Input: pipeline.Frames(m.Rate, input), Outputs: []pipeline.Output{captions}}
		if audio {
			plan.Outputs = append(plan.Outputs, pipeline.To(routing.Voice, deliver))
		}
		if player != nil {
			plan.Outputs = append(plan.Outputs, pipeline.To(routing.Voice, pipeline.SinkFunc(func(_ context.Context, f contract.Frame) error { player.Write(f.Data); return nil })))
		}
		plan.Process.Open = func(ctx context.Context, _ routing.Content, reliable bool) (*engine.Session, error) {
			return c.openLocalSession(ctx, config, binding, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Params: raw, ReliableAudio: reliable})
		}
		pipe, err := pipeline.StartPlan(ctx, plan)
		if err != nil {
			cleanup()
			return nil, err
		}
		return func() error {
			defer cleanup()
			err := pipe.Wait()
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if err != nil {
				return errors.New("实时翻译中断，请检查渠道、额度和网络")
			}
			return nil
		}, nil
	}
	return transform, nil
}

// 授权绑定配置快照。渠道重建时，同名 profile 也可能已更换模型或额度。
// 只在登记会话时和重建互斥，核对直连模型与能力后才能 Start。
func (c *Core) openLocalSession(ctx context.Context, config *built, binding engine.ProfileBinding, options engine.OpenOptions) (*engine.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	changed := errors.New("模型配置已改变，请重新选择")
	c.chMu.Lock()
	if c.built.Load() != config || !binding.Valid() {
		c.chMu.Unlock()
		return nil, changed
	}
	s, err := binding.Open(ctx, options)
	c.chMu.Unlock()
	if err != nil {
		return nil, errors.New("无法建立本机模型会话，请检查模型设置")
	}
	profile := binding.Info()
	spec, ok := s.Spec()
	if !ok || profile.Spec == nil || s.Info().Via != "" || s.Info().Driver != profile.Driver || !reflect.DeepEqual(spec, *profile.Spec) || ctx.Err() != nil {
		s.Cancel()
		<-s.Done()
		return nil, changed
	}
	return s, nil
}
