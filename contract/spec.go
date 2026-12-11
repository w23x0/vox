package contract

// AudioFormat 描述一路 PCM/编码音频的格式。Frame.Codec 只说"是什么编码"，
// 采样率和声道数不随每帧携带，而是由模型在 Spec 里一次性声明——这和 SDP 里
// "编码名 + 时钟频率"分开协商是同一个思路，省得每 20ms 一帧都重复同样的元数据。
type AudioFormat struct {
	Codec    string `json:"codec"`
	Rate     int    `json:"rate"`
	Channels int    `json:"channels"`
}

// Spec 是模型对自身能力的声明：支持哪些交互形态、要什么样的输入音频、给出什么样的输出音频。
// 调用方据此准备采集参数、选择播放格式，而不是把"阿里云要 16k、出 24k"硬编码在应用里。
type Spec struct {
	Modes []Mode `json:"modes"`
	// Description 是这个模型能做什么的中文说明（输入输出、调用方式、语种、功能和限制），给 App 用户和插件作者看。
	// driver 从自己的已知模型表（KnownModel.Description，见 channel.go）里取，只写一处；表里没有的模型留空。
	// 只给人看：程序挑模型、校验参数看下面的结构化字段。
	Description string `json:"description,omitempty"`
	// Input / Output 是模型收、出哪几大类帧（text / audio / image），空 = 没声明。
	// 合成语音、生成图片这类没有专门能力结构体的模型，调用方靠它（加上 Modes、AudioIn / AudioOut）认出来，
	// 约定见 ability.go。具体音频格式仍以 AudioIn / AudioOut 为准。
	Input  []Kind `json:"input_kinds,omitempty"`
	Output []Kind `json:"output_kinds,omitempty"`
	// LiveTranslate 非 nil 表示能做实时语音翻译（见 ability.go）。调用方按「能做什么」挑模型，不按厂商名挑。
	LiveTranslate *LiveTranslate `json:"live_translate,omitempty"`
	// Transcribe 非 nil 表示能做语音识别（转写，见 ability.go）。
	Transcribe *Transcribe  `json:"transcribe,omitempty"`
	AudioIn    *AudioFormat `json:"audio_in,omitempty"`  // nil = 不收音频
	AudioOut   *AudioFormat `json:"audio_out,omitempty"` // nil = 不出音频
	// Upstream 是背后实际调用的厂商模型，写成模型目录里的 "provider/id"（如 alibaba-cn/qwen-flash），
	// 网关据此查上下文长度、模态、价格。空 = 不对应任何厂商模型（echo 这类）或 driver 没声明。
	Upstream string `json:"upstream,omitempty"`
}

// Describer 是 Model 的可选接口。没实现的模型被视为"能力未声明"，调用方只能按约定使用。
// 做成可选而不是塞进 Model，是为了不强迫每个 driver（比如 echo）都写一份声明。
type Describer interface {
	Spec() Spec
}

// Caption 是实时字幕的一条快照，放在 KindText 帧里（Codec = CodecCaption，Data = JSON）。
//
// 语音类模型（识别、翻译、全模态对话）都会对"同一句话"反复修正，所以这里传快照而不是增量：
// 同一 ID 的后一条完整覆盖前一条，接收方无需关心厂商是 delta 累加还是 text+stash 改写。
type Caption struct {
	Role  string `json:"role"`          // CaptionSource 原文 / CaptionTarget 译文或回答
	ID    string `json:"id"`            // 同一句话的所有快照共享 ID
	Ref   string `json:"ref,omitempty"` // 译文所对应原文句子的 ID，用于把两行并排展示
	Text  string `json:"text"`          // 这句话到目前为止的完整文本
	Final bool   `json:"final"`         // true 后不会再有同 ID 的快照
	// Speaker 是模型自己分出来的说话人标签：只有开了 diarize 的转写模型填，写法照各家原样（如 0、spk:0）。
	Speaker string `json:"speaker,omitempty"`
}

const (
	CaptionSource = "source"
	CaptionTarget = "target"
)
