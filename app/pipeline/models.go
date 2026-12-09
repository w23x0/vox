package pipeline

import (
	"errors"
	"fmt"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"

	// 编进哪些 driver 就有哪些厂商可选：它们在 init 里注册，并通过 contract.Presetter 报上自己的预设。
	// App 不认识具体厂商，只看内核报上来的能力。
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/gemini" // 仅对照文档 / SDK，未真测
	_ "github.com/w23x0/Vox/drivers/openai" // 仅对照文档 / SDK，未真测
)

// Vendor 是一家模型厂商（来自 driver 的 contract.Presetter），App 按厂商各存一把密钥。
type Vendor struct {
	contract.Vendor
	Driver string `json:"driver"`
}

// Vendors 列出编进来的厂商，按 driver 名排序。
func Vendors() []Vendor {
	var out []Vendor
	for _, p := range contract.Presetters() {
		out = append(out, Vendor{Vendor: p.Vendor(), Driver: p.Driver})
	}
	return out
}

// profileName 是预设在租户里的 profile 名，也是通过接口调用时的模型名。
func profileName(driver, preset string) string { return driver + "/" + preset }

// Profiles 把有密钥的厂商的全部预设变成租户 profile。keys 按 Vendor.ID 给出，密钥只在内存里传给 driver。
func Profiles(keys map[string]string) map[string]engine.Profile {
	out := map[string]engine.Profile{}
	for _, p := range contract.Presetters() {
		k := keys[p.Vendor().ID]
		if k == "" {
			continue
		}
		for _, ps := range p.Presets(k) {
			out[profileName(p.Driver, ps.Name)] = engine.Profile{Driver: p.Driver, Config: ps.Config}
		}
	}
	return out
}

// Model 是一个实时翻译模型选项。
type Model struct {
	Name       string `json:"name"` // profile 名
	Title      string `json:"title"`
	Vendor     string `json:"vendor"` // Vendor.ID
	VendorName string `json:"vendorName"`
	// Translate 是模型声明的语种能力；Unavailable 非空（用不了）时可能为 nil。
	Translate *contract.LiveTranslate `json:"translate"`
	// AudioOut：模型出 PCM16 译音。不出的模型只能用在关掉译音（只开字幕）的流水线上。
	AudioOut bool `json:"audioOut"`
	// Unavailable 说明为什么这个模型现在用不了（没填密钥、输入音频格式不适配……）；空 = 可用。
	Unavailable string `json:"unavailable,omitempty"`
}

// Models 列出所有能做实时翻译的预设，顺序 = 厂商按 driver 名、厂商内按 driver 给的顺序（自动选择时靠前的优先）。
// 没有密钥的厂商的预设也列出来，标明原因，让界面能告诉用户填了谁的密钥就能用。t 可以为 nil（一个密钥都没有）。
func Models(t *engine.Tenant) []Model {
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
	add := func(m Model, spec *contract.Spec, ok bool) {
		switch {
		case !ok:
			m.Unavailable = "未填写" + m.VendorName + "密钥"
		case spec == nil || spec.LiveTranslate == nil:
			return // 不是实时翻译模型
		case !pcm(spec.AudioIn):
			m.Translate = spec.LiveTranslate
			m.Unavailable = "音频格式不适配（需要 PCM16 输入）"
		default:
			m.Translate = spec.LiveTranslate
			m.AudioOut = pcm(spec.AudioOut)
		}
		if m.Title == "" {
			m.Title = m.Name
		}
		out = append(out, m)
	}
	for _, p := range contract.Presetters() {
		v := p.Vendor()
		for _, ps := range p.Presets("") {
			name := profileName(p.Driver, ps.Name)
			seen[name] = true
			spec, ok := specs[name]
			add(Model{Name: name, Title: ps.Title, Vendor: v.ID, VendorName: v.Name}, spec, ok)
		}
	}
	// 租户里不是预设来的 profile（测试用的回环 driver、别的电脑借来的、以后用户自己配的）也算，只要声明了实时翻译。
	// 本机没编进这个 driver、只有别的电脑上有的模型是一条路线，没有 driver 名，厂商就写「别的电脑」。
	for _, pi := range profiles {
		if !seen[pi.Name] {
			vendor := pi.Driver
			if vendor == "" && pi.Route != nil {
				vendor = "别的电脑"
			}
			add(Model{Name: pi.Name, Vendor: vendor, VendorName: vendor}, pi.Spec, true)
		}
	}
	return out
}

func pcm(a *contract.AudioFormat) bool { return a != nil && a.Codec == contract.CodecPCM16 }

// errNoAudioOut 是模型不出译音、而流水线开着译音输出。
const errNoAudioOut = "不出译音，只能关掉译音、只开字幕"

// ErrNoModel 是没有任何可用模型（一把密钥都没填）。
var ErrNoModel = errors.New("还没有可用的翻译模型，请先在「模型」里填写任意一家厂商的密钥，或添加能借用的别的电脑")

// Pick 按源 / 目标语种选模型。name 非空 = 用户指定了模型，做不到就报原因；空 = 自动选第一个做得到的。
// source 空或 "auto" 表示自动识别。audio 表示流水线开着译音输出，这时模型还得出 PCM16 译音。
func Pick(models []Model, name, source, target string, audio bool, names func(string) string) (Model, error) {
	if name != "" {
		for _, m := range models {
			if m.Name != name {
				continue
			}
			if m.Unavailable != "" {
				return Model{}, fmt.Errorf("%s 现在用不了：%s", m.Title, m.Unavailable)
			}
			if why := Why(m.Translate, source, target, names); why != "" {
				return Model{}, fmt.Errorf("%s %s", m.Title, why)
			}
			if audio && !m.AudioOut {
				return Model{}, fmt.Errorf("%s %s", m.Title, errNoAudioOut)
			}
			return m, nil
		}
		return Model{}, fmt.Errorf("没有名为 %q 的模型", name)
	}
	any, pairOK := false, false
	for _, m := range models {
		if m.Unavailable != "" {
			continue
		}
		any = true
		if Why(m.Translate, source, target, names) != "" {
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
		return Model{}, fmt.Errorf("已填密钥的模型里，能把%s译成%s的都%s", src, names(target), errNoAudioOut)
	}
	return Model{}, fmt.Errorf("已填密钥的模型里，没有能把%s译成%s的", src, names(target))
}

// Why 说明模型为什么做不到这对语种；做得到返回空。names 把语种代码换成显示名。
func Why(t *contract.LiveTranslate, source, target string, names func(string) string) string {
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
	if !t.CanTarget(target) {
		return "不支持译成" + names(target)
	}
	return ""
}
