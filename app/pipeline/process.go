package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// Process 打开一次尚未 Start 的底座会话。want 是所有去向需要的内容，
// reliable 要求用 engine.OpenOptions.ReliableAudio。选路留给底座。
// 自定义处理也可在 Open 里调用 Tenant.OpenModel，生命周期交给流水线。
type Process struct {
	Open       func(ctx context.Context, want routing.Content, reliable bool) (*engine.Session, error)
	directRate int
}

// Direct 直接交付原声，不打开模型。必须显式选用，模型出错不会退回原声。
func Direct(rate int) Process { return Process{directRate: rate} }

// Translate 只用调用方指定的 profile。只要字幕且模型允许时，不生成译音。
func Translate(t *engine.Tenant, profile, from, to string) Process {
	return Process{Open: func(ctx context.Context, want routing.Content, reliable bool) (*engine.Session, error) {
		if to == "" {
			return nil, errors.New("pipeline: target language is required")
		}
		audio := want&routing.Voice != 0
		spec, err := specOf(t, profile, audio)
		if err != nil {
			return nil, err
		}
		if why := Why(spec.LiveTranslate, from, to, !audio, LanguageName); why != "" {
			return nil, fmt.Errorf("%s %s", profile, why)
		}
		params := TranslationParams(from, to, audio, spec.LiveTranslate)
		s, err := t.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Params: params, ReliableAudio: reliable})
		if err != nil {
			return nil, err
		}
		// 路线的预览可能来自另一个候选，打开后要核实这次真正使用的模型。
		actual, ok := s.Spec()
		if !ok || Why(actual.LiveTranslate, from, to, !audio, LanguageName) != "" ||
			!audio && actual.LiveTranslate.TextOnly != spec.LiveTranslate.TextOnly {
			discardSession(s)
			return nil, fmt.Errorf("pipeline: profile %q cannot perform the requested translation", profile)
		}
		return s, nil
	}}
}

// TranslationParams 生成实时翻译会话参数。仅在明确只要字幕且模型支持时，
// 才请求关闭译音。自动识别无需指定源语种。
func TranslationParams(from, to string, audio bool, ability *contract.LiveTranslate) json.RawMessage {
	params := map[string]string{"target_language": to}
	if from != "" && from != "auto" {
		params["source_language"] = from
	}
	if !audio && ability != nil && ability.TextOnly {
		params["modality"] = "text"
	}
	b, _ := json.Marshal(params)
	return b
}

func specOf(t *engine.Tenant, profile string, audio bool) (contract.Spec, error) {
	if t != nil && profile != "" {
		for _, pi := range t.Profiles() {
			if pi.Name == profile && pi.Spec != nil {
				return *pi.Spec, checkPCM(*pi.Spec, audio)
			}
		}
	}
	return contract.Spec{}, fmt.Errorf("pipeline: profile %q not configured", profile)
}

func checkPCM(spec contract.Spec, audio bool) error {
	switch {
	case !slices.Contains(spec.Modes, contract.Duplex):
		return errors.New("pipeline: model does not support duplex")
	case !MonoPCM16(spec.AudioIn):
		return errors.New("pipeline: model must accept mono pcm16")
	case audio && !MonoPCM16(spec.AudioOut):
		return errors.New("pipeline: model must produce mono pcm16")
	}
	return nil
}

// 尚未 Start 的会话也可能由底座的取消回调异步收尾。等待移出租户后再返回，
// 防止调用方在收到失败后立即重试时仍占着并发名额。
func discardSession(s *engine.Session) {
	s.Cancel()
	<-s.Done()
}
