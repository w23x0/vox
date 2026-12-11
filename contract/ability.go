package contract

import "slices"

// 「能做什么」的声明。Spec 里的 Modes / AudioIn / AudioOut 只说明怎么收发帧，说不清一个模型能不能做实时翻译、
// 能不能指定源语种；应用想按能力挑模型（而不是在代码里写死某家厂商的模型名），就得由 driver 在这里声明。
//
// 实时翻译、语音识别各有一个结构体、一个 Spec 字段，只放调用方挑模型、填参数时真要用到的东西（流水线、参数校验在用）。
// 不做成通用的键值表：键值表谁都能往里塞，调用方就没法依赖。
//
// 别的模型（合成语音、生成图片……）不再加能力结构体：各家差异大，结构体写不全，每个模型能做什么写在
// Spec.Description（来自 KnownModel.Description）里给人看；程序靠 Modes、Input / Output、AudioIn / AudioOut 认出它们，
// 调用形状按本文件末尾的约定。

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

// ---------- 没有能力结构体的模型：调用约定 ----------
//
// 合成语音（TTS）：输入一段文字，输出语音。
//
//	Spec    Modes 含 Unary 和 / 或 ServerStream（Unary = 合成完一次给出，ServerStream = 边合成边出）；
//	        Input = [text]，Output = [audio]；AudioOut 声明缺省输出格式（尽量 pcm16 单声道，网关好转换）；AudioIn = nil。
//	输入    纯文本帧（CodecText），多帧按顺序拼成一段；消息帧取其中的文字。没有文字、或收到音频 / 图片帧，报 ErrBadInput。
//	输出    若干 KindAudio 帧（按顺序拼起来就是整段语音），最后一个 turn_end。帧的 Codec 是实际编码：
//	        pcm16 时采样率 / 声道按 AudioOut（或调用参数 sample_rate）；压缩格式（如 mp3）时 Data 是编码后文件的连续片段。
//	参数    统一名字，driver 翻译成各家字段，不支持的报 ErrBadInput：
//	          voice        音色名（各家自己的音色 ID，原样传）
//	          language     文字的语种代码（有的模型要、有的自动判断）
//	          format       输出编码（Vox 的 codec 名：pcm16、mp3、opus……）；空 = AudioOut 声明的
//	          sample_rate  输出采样率；空 = AudioOut 声明的
//	          instructions 语气 / 风格提示（只有支持的模型收）
//	          speed        语速倍数（只有支持的模型收）
//	        其余厂商特有的参数照厂商的名字透传，driver 在包注释里写清收哪些。
//	用量    按字符计费的报 InputChars，按 token 的报 token，按时长的报 OutputAudioSeconds，只报上游真实返回的数。
//
// 生成图片：输入文字提示（可选再给图片，做编辑 / 参考图），输出图片。
//
//	Spec    Modes = [Unary]；Input = [text]（能收参考图的再加 image），Output = [image]；AudioIn / AudioOut = nil。
//	输入    纯文本帧（或消息帧里的文字）拼成提示词；KindImage 帧（CodecPNG / CodecJPEG / CodecWebP，一帧一张完整文件）
//	        是要编辑的原图或参考图，不支持的模型收到要报 ErrBadInput。提示词为空报 ErrBadInput。
//	输出    每张图一个 KindImage 帧（Codec 是 png / jpeg / webp，Data 是完整文件），最后一个 turn_end。
//	        厂商改写过提示词时，可以在对应图片帧之前发一个纯文本帧（改写后的提示词），没有就不发。
//	参数    统一名字，不支持的报 ErrBadInput：
//	          size     "宽x高"（像素，如 "1024x1024"），driver 换成各家的写法；空 = 厂商默认
//	          n        张数；空 = 1
//	          format   输出编码 png / jpeg / webp；空 = 厂商默认
//	        其余（quality、style、seed、negative_prompt……）照厂商的名字透传，driver 在包注释里写清收哪些。
//	用量    按张计费的报 Images，按 token 的报 token（图片 token 填 InputImageTokens 等细分）。
//
// 兼容接口（gateway/compatgw）的 /v1/audio/speech、/v1/images/generations 按这两条约定调模型。
