package contract

import "slices"

// 「能做什么」的声明。Spec 里的 Modes / AudioIn / AudioOut 只说明怎么收发帧，说不清一个模型能不能做实时翻译、
// 能不能指定源语种；应用想按能力挑模型（而不是在代码里写死某家厂商的模型名），就得由 driver 在这里声明。
//
// 每种能力一个结构体、一个 Spec 字段，只放调用方挑模型、填参数时真要用到的东西。
// 以后有别的能力（实时识别、合成……）照样加字段，不做成通用的键值表：键值表谁都能往里塞，调用方就没法依赖。

// LiveTranslate：实时语音翻译。Duplex，输入一路语音，输出译文语音 + 原文 / 译文字幕（contract.Caption）。
//
// 调用参数（Call.Params，JSON）统一用这几个名字，driver 负责翻译成各家的字段：
//
//	target_language  目标语种代码，必填
//	source_language  源语种代码；空或 "auto" = 自动识别
//
// 语种代码用厂商文档里的写法（基本是 ISO 639-1，少数如 yue、fil 是三字母）。
type LiveTranslate struct {
	// Targets 是能出「译文 + 译音」的目标语种。空 = driver 没拿到官方的语种表，调用方只能让用户自己试。
	Targets []string `json:"targets,omitempty"`
	// Sources 是可以指定的源语种。空 = 不能指定（只能自动识别）。
	Sources []string `json:"sources,omitempty"`
	// AnySource：可以指定源语种，但官方没给语种表（只是把它当识别提示），任何代码都能传。
	AnySource bool `json:"any_source,omitempty"`
	// AutoSource：能自动识别源语种。
	AutoSource bool `json:"auto_source"`
}

// CanTarget 报告能否翻成 lang。Targets 为空（没有官方语种表）时一律返回 true。
func (t *LiveTranslate) CanTarget(lang string) bool {
	return t != nil && (len(t.Targets) == 0 || slices.Contains(t.Targets, lang))
}

// CanSource 报告能否按源语种 lang 工作；lang 为空或 "auto" 表示自动识别。
func (t *LiveTranslate) CanSource(lang string) bool {
	if t == nil {
		return false
	}
	if lang == "" || lang == "auto" {
		return t.AutoSource
	}
	return t.AnySource || slices.Contains(t.Sources, lang)
}
