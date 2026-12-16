package captiongw

import (
	"context"
	"encoding/json"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

// Voice 是插件或应用交给本机的原声副本。Frames 中各片 PCM 的所有权随发送转交。
// 停止读取不应影响游戏的原通话。关掉 Frames 表示这一段说完了。
type Voice struct {
	Source routing.Source
	Format contract.AudioFormat
	Frames <-chan []byte
}

// Snapshot 在本机给字幕附上已确认的来源和目标语种。语句 ID 只在同一个来源中比较。
type Snapshot struct {
	Source   routing.Source
	Language string
	Caption  contract.Caption
}

// Display 由应用分给当前显示位置，可在预览与定稿之间切换。
type Display func(context.Context, Snapshot) error

// LocalModel 只在本机使用，不参与协商消息。
type LocalModel struct {
	Tenant  *engine.Tenant
	Profile string
}

// Supports 在协商前检查直连 profile 支持的语种和格式，不签发令牌或调用厂商。
func (m LocalModel) Supports(language string, format contract.AudioFormat) bool {
	_, ok := m.bind(language, format)
	return ok
}

func (m LocalModel) bind(language string, format contract.AudioFormat) (engine.ProfileBinding, bool) {
	if m.Tenant == nil || m.Profile == "" || !languageTag.MatchString(language) {
		return engine.ProfileBinding{}, false
	}
	b, ok := m.Tenant.BindProfile(m.Profile)
	s := b.Info().Spec
	return b, ok && s != nil && compatible(*s) && *s.AudioIn == format && s.LiveTranslate.CanTarget(language, true)
}

func translationParams(language string, ability *contract.LiveTranslate) json.RawMessage {
	p := map[string]string{"target_language": language}
	if ability.TextOnly {
		p["modality"] = "text"
	}
	b, _ := json.Marshal(p)
	return b
}

// TranslateLocal 可单独使用。输入可以是本机采集的原声，也可以是从游戏收到的音频。
// 不需要其他人的身份、Vox 凭证或协商连接。只在有合法输入时调用一次模型。
func TranslateLocal(ctx context.Context, voice Voice, language string, m LocalModel, display Display) error {
	if voice.Frames == nil || voice.Source.Session == "" || voice.Source.Track == "" || voice.Source.Origin == "" || display == nil {
		return contract.ErrBadInput
	}
	binding, ok := m.bind(language, voice.Format)
	if !ok {
		return node.ErrNoRoute
	}
	return translateBound(ctx, voice, language, binding, display)
}

func translateBound(ctx context.Context, voice Voice, language string, binding engine.ProfileBinding, display Display) error {
	var first []byte
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case first = <-voice.Frames:
	}
	if !validPCM(first, voice.Format.Rate) {
		return contract.ErrBadInput
	}
	pi := binding.Info()
	params := translationParams(language, pi.Spec.LiveTranslate)
	s, err := binding.Open(ctx, engine.OpenOptions{Profile: pi.Name, Mode: contract.Duplex, Params: params, ReliableAudio: true})
	if err == engine.ErrUnknownProfile {
		return node.ErrNoRoute
	}
	if err != nil {
		return err
	}
	defer func() { s.Cancel(); <-s.Done() }()
	spec, ok := s.Spec()
	if !ok || s.Info().Via != "" || !compatible(spec) || *spec.AudioIn != voice.Format || !spec.LiveTranslate.CanTarget(language, true) {
		return node.ErrNoRoute
	}
	sub := s.Subscribe(queue.Reliable, 64, contract.KindText)
	defer sub.Close()
	s.Start()
	sent := make(chan error, 1)
	go func() {
		data := first
		for {
			if !validPCM(data, voice.Format.Rate) {
				sent <- contract.ErrBadInput
				s.Cancel()
				return
			}
			if err := s.Send(s.Context(), contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: data}); err != nil {
				sent <- err
				return
			}
			select {
			case <-s.Context().Done():
				sent <- node.ErrClosed
				return
			case b, ok := <-voice.Frames:
				if !ok {
					s.CloseInput()
					sent <- nil
					return
				}
				data = b
			}
		}
	}()
	for f := range sub.C() {
		if f.Codec != contract.CodecCaption {
			continue
		}
		cap, err := decodeCaption(f.Data)
		if err != nil {
			return err
		}
		if cap.Role == contract.CaptionSource {
			continue
		}
		if cap.Role != contract.CaptionTarget {
			return errCaption
		}
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err := display(ctx, Snapshot{Source: voice.Source, Language: language, Caption: cap}); err != nil {
			return err
		}
	}
	<-s.Done()
	inputErr := <-sent
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if inputErr == contract.ErrBadInput {
		return inputErr
	}
	if err := s.Err(); err != nil {
		return err
	}
	if err := sub.Err(); err != nil {
		return err
	}
	return inputErr
}
