package contract

import "slices"

// 「能做什么」的声明。Spec 里的 Modes / AudioIn / AudioOut 只说明怎么收发帧，说不清一个模型能不能做实时翻译、
// 能不能指定源语种；应用想按能力挑模型（而不是在代码里写死某家厂商的模型名），就得由 driver 在这里声明。
//
// 每种能力一个结构体、一个 Spec 字段，只放调用方挑模型、填参数时真要用到的东西。
// 以后有别的能力（合成……）照样加字段，不做成通用的键值表：键值表谁都能往里塞，调用方就没法依赖。

// LiveTranslate：实时语音翻译。Duplex，输入一路语音，输出译文语音 + 原文 / 译文字幕（contract.Caption）。
//
// 调用参数（Call.Params，JSON）统一用这几个名字，driver 负责翻译成各家的字段：
//
//	target_language  目标语种代码，必填
//	source_language  源语种代码；空或 "auto" = 自动识别
//	modality         输出形态：空或 "audio" = 字幕 + 译音（默认）；"text" = 只出字幕、不生成译音。
//	                 只有声明了 TextOnly 的模型收 "text"，其余 driver 收到要明确报错（ErrBadInput），不能悄悄照出译音。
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
	// TextOnly：能只出字幕不生成译音（调用参数 modality = "text"）。不能的模型只开字幕时照样生成译音，
	// 调用方只能丢掉，服务商可能照样按语音输出计费。
	TextOnly bool `json:"text_only,omitempty"`
	// TextTargets 是只出字幕时能翻成的全部目标语种（有的厂商只出文字时语种更多）。空 = 和 Targets 相同。
	// 只在 TextOnly 时有意义。
	TextTargets []string `json:"text_targets,omitempty"`
}

// CanTarget 报告能否翻成 lang。textOnly = 会话按只出字幕打开（模型声明了 TextOnly 才算数，否则按 Targets 判断）。
// 对应的语种表为空（没有官方语种表）时一律返回 true。
func (t *LiveTranslate) CanTarget(lang string, textOnly bool) bool {
	if t == nil {
		return false
	}
	list := t.Targets
	if textOnly && t.TextOnly && len(t.TextTargets) > 0 {
		list = t.TextTargets
	}
	return len(list) == 0 || slices.Contains(list, lang)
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

// Transcribe：语音识别（转写）。输入一路语音，输出原文：
//
//	Duplex  边说边出原文字幕快照（contract.Caption，role=source，同一句同一 ID，句末 final）
//	Unary   送完音频、关掉输入后出一个纯文本帧（全文）+ turn_end
//
// 调用参数（Call.Params，JSON）统一用这几个名字，driver 负责翻译成各家的字段：
//
//	source_language  语种代码；空或 "auto" = 自动识别
//	vocabulary       自定义词表（字符串数组），让模型偏向识别这些词（人名、术语）。
//	                 只有 Vocabulary > 0 的模型收，最多 Vocabulary 个
//	diarize          true = 让模型自己在混在一起的声音里分说话人。只有声明了 Diarize 的模型收；
//	                 结果里每一段另发一条定稿的原文字幕，Caption.Speaker 是模型给的标签（各家写法不同，原样转交）
//
// 不支持的参数、超过上限的词表，driver 要明确报错（ErrBadInput），不能悄悄丢掉。
// 语种代码用厂商文档里的写法（阿里云是 zh、en 这类 ISO 639-1，Google 是 cmn-Hans-CN 这类 BCP-47）。
type Transcribe struct {
	// Languages 是可以指定的语种。空 = 不能指定（只能自动识别），除非 AnyLanguage。
	Languages []string `json:"languages,omitempty"`
	// AnyLanguage：任何语种代码都能传，由上游判断（官方没给语种表，或者给的表不全、语种只当识别提示）。
	AnyLanguage bool `json:"any_language,omitempty"`
	// AutoLanguage：不指定语种时能自动识别。
	AutoLanguage bool `json:"auto_language"`
	// Diarize：能自己区分说话人（调用参数 diarize = true）。
	Diarize bool `json:"diarize,omitempty"`
	// Vocabulary 是一次调用最多能带的自定义词数；0 = 不支持自定义词表。
	Vocabulary int `json:"vocabulary,omitempty"`
}

// CanLanguage 报告能否按语种 lang 识别；lang 为空或 "auto" 表示自动识别。
func (t *Transcribe) CanLanguage(lang string) bool {
	if t == nil {
		return false
	}
	if lang == "" || lang == "auto" {
		return t.AutoLanguage
	}
	return t.AnyLanguage || slices.Contains(t.Languages, lang)
}
