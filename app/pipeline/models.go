package pipeline

import (
	"errors"
	"fmt"

	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// Model 是一个实时翻译模型选项。
type Model struct {
	Name    string `json:"name"`    // profile 名
	Title   string `json:"title"`   // 模型给人看的名字
	Channel string `json:"channel"` // 渠道名；不是渠道来的 profile 写 driver 名，本机路线写「路线」
	// Translate 是模型声明的语种能力。
	Translate *contract.LiveTranslate `json:"translate"`
	InputRate int                     `json:"inputRate,omitempty"` // 单声道 PCM16 输入采样率
	// AudioOut：模型出 PCM16 译音。不出的模型只能用在关掉声音输出（只开字幕）的流水线上。
	AudioOut bool `json:"audioOut"`
	// Unavailable 说明为什么这个模型现在用不了（输入音频格式不适配……）；空 = 可用。
	Unavailable string `json:"unavailable,omitempty"`
}

// Label 是「渠道名 / 模型名」，同一个模型挂在两个渠道下时靠它分清。
func (m Model) Label() string {
	if m.Channel == "" {
		return m.Title
	}
	return m.Channel + " / " + m.Title
}

// Models 列出租户里能做实时翻译的模型（以 driver 打开后声明的 Spec 为准）。
// 传入 entries 时只列其中可用的 profile，保持给定顺序。nil 表示列出租户的全部可见 profile。
// 打不开的（没填密钥……）不在租户里，不列：不知道它能做什么。t 可以为 nil。
func Models(t *engine.Tenant, entries []channel.Entry) []Model {
	var profiles []engine.ProfileInfo
	if t != nil {
		profiles = t.Profiles()
	}
	specs := map[string]*contract.Spec{}
	for _, pi := range profiles {
		specs[pi.Name] = pi.Spec
	}
	seen := map[string]bool{}
	var out []Model
	add := func(m Model, spec *contract.Spec) {
		switch {
		case spec == nil || spec.LiveTranslate == nil:
			return // 不是实时翻译模型
		case checkPCM(*spec, false) != nil:
			m.Translate = spec.LiveTranslate
			m.Unavailable = "需要双向实时会话及单声道 PCM16 输入"
		default:
			m.Translate = spec.LiveTranslate
			m.InputRate = spec.AudioIn.Rate
			m.AudioOut = MonoPCM16(spec.AudioOut)
		}
		if m.Title == "" {
			m.Title = m.Name
		}
		out = append(out, m)
	}
	for _, e := range entries {
		spec, ok := specs[e.Profile]
		if !ok || seen[e.Profile] || e.Unavailable != "" {
			continue
		}
		seen[e.Profile] = true
		add(Model{Name: e.Profile, Title: e.Title, Channel: e.ChannelName}, spec)
	}
	if entries == nil {
		for _, pi := range profiles {
			ch := pi.Driver
			if ch == "" && pi.Route != nil {
				ch = "路线"
			}
			add(Model{Name: pi.Name, Channel: ch}, pi.Spec)
		}
	}
	return out
}

// MonoPCM16 报告音频格式是否适合本机单声道采集或播放。
func MonoPCM16(a *contract.AudioFormat) bool {
	return a != nil && a.Codec == contract.CodecPCM16 && a.Channels == 1 && validRate(a.Rate)
}

func validRate(rate int) bool { return rate >= 8000 && rate <= 192000 }

// TextOnly 报告这条流水线能不能让模型只出文字：只开字幕（audio = false），且模型声明了能只出文字。
// 能的话会话参数带 modality=text，模型不生成译音；不能的话模型照样生成译音，流水线丢掉（可能照样按语音计费）。
func TextOnly(m Model, audio bool) bool { return !audio && m.Translate != nil && m.Translate.TextOnly }

// errNoAudioOut 是模型不出译音、而流水线开着声音输出。
const errNoAudioOut = "不出译音，只能关掉声音输出、只开字幕"

// ErrNoModel 是没有任何可用的实时翻译模型。
var ErrNoModel = errors.New("还没有可用的翻译模型，请先在「模型」里给渠道填写密钥、添加能做实时翻译的模型")

// Pick 按源 / 目标语种选模型。name 非空 = 用户指定了模型，做不到就报原因；空 = 自动选第一个做得到的。
// source 空或 "auto" 表示自动识别。audio 表示流水线开着声音输出，这时模型还得出 PCM16 译音；
// 关着声音输出时，能只出文字的模型按只出文字的语种表判断（见 TextOnly）。
func Pick(models []Model, name, source, target string, audio bool, names func(string) string) (Model, error) {
	if name != "" {
		for _, m := range models {
			if m.Name != name {
				continue
			}
			if m.Unavailable != "" {
				return Model{}, fmt.Errorf("%s 现在用不了：%s", m.Label(), m.Unavailable)
			}
			if why := Why(m.Translate, source, target, !audio, names); why != "" {
				return Model{}, fmt.Errorf("%s %s", m.Label(), why)
			}
			if audio && !m.AudioOut {
				return Model{}, fmt.Errorf("%s %s", m.Label(), errNoAudioOut)
			}
			return m, nil
		}
		return Model{}, fmt.Errorf("模型 %q 现在用不了：渠道没填密钥、已删除，或它不能做实时翻译。请在「模型」里检查，或换一个", name)
	}
	any, pairOK := false, false
	for _, m := range models {
		if m.Unavailable != "" {
			continue
		}
		any = true
		if Why(m.Translate, source, target, !audio, names) != "" {
			continue
		}
		pairOK = true
		if !audio || m.AudioOut {
			return m, nil
		}
	}
	if !any {
		return Model{}, ErrNoModel
	}
	src := "自动识别的语种"
	if source != "" && source != "auto" {
		src = names(source)
	}
	if pairOK {
		return Model{}, fmt.Errorf("可用的模型里，能把%s译成%s的都%s", src, names(target), errNoAudioOut)
	}
	return Model{}, fmt.Errorf("可用的模型里，没有能把%s译成%s的", src, names(target))
}

// Why 说明模型为什么做不到这对语种；做得到返回空。captionsOnly = 流水线只开字幕（能只出文字的模型换用对应的语种表）。
// names 把语种代码换成显示名。
func Why(t *contract.LiveTranslate, source, target string, captionsOnly bool, names func(string) string) string {
	if t == nil {
		return "没有声明实时翻译能力"
	}
	if !t.CanSource(source) {
		if source == "" || source == "auto" {
			return "不能自动识别源语种"
		}
		if !t.AnySource && len(t.Sources) == 0 {
			return "只能自动识别源语种，不能指定"
		}
		return "不支持源语种" + names(source)
	}
	if !t.CanTarget(target, captionsOnly) {
		if !captionsOnly && t.TextOnly && t.CanTarget(target, true) {
			return "只有关掉声音输出、只开字幕时才能译成" + names(target)
		}
		return "不支持译成" + names(target)
	}
	return ""
}
