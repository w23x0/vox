package dashscope

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/w23x0/Vox/contract"
)

// Channel / ChannelConfig 实现 contract.Channeler：桌面 App 让用户配「渠道 → 模型」，
// 不用知道百炼的配置怎么写。地址留空时用 auto，按密钥自动识别北京站 / 国际站（见 region.go）。
func (Driver) Channel() contract.ChannelInfo {
	return contract.ChannelInfo{
		Name: "阿里云百炼", Endpoint: defaultEndpoint, KeyEnv: defaultKeyEnv,
		Models: knownModels,
	}
}

// knownModels 是官方地址上的已知模型，内置渠道模板带上它们；Description 也是各模型 Spec.Description 的唯一出处。
var knownModels = []contract.KnownModel{
	// 3.8 效果更好，但只能自动识别源语种；要指定源语种时只能用 3.5。
	{ID: "qwen3.8-livetranslate-flash-realtime", Title: "通义千问 3.8 实时翻译",
		Description: "实时语音翻译（Duplex）：边听边出译音，同时给原文和译文字幕。收 16 kHz 单声道语音，出 24 kHz 译音。" +
			"源语种只能自动识别；能译成 29 种语言并出译音，只出字幕时（不生成译音）共 60 种。可选音色。" +
			"约 60 秒没识别到说话会被服务端断开（自动重连）。真测过。"},
	{ID: "qwen3.5-livetranslate-flash-realtime", Title: "通义千问 3.5 实时翻译（可指定源语种）",
		Description: "实时语音翻译（Duplex）：和 3.8 同一套接口，效果稍弱，但可以指定源语种（60 种）或自动识别。" +
			"能译成 29 种语言并出译音，只出字幕时共 60 种。收 16 kHz、出 24 kHz 单声道。"},
	{ID: defaultModel, Title: "通义千问 Flash",
		Description: "文本对话（Unary / 流式）：通义千问 Flash，快、便宜，适合翻译、改写、摘要这类短文本任务。只收文字，经 /v1/chat/completions 等接口调。"},
	// 语音识别（contract.Transcribe）。整段版真测过（Unary，手动提交一段识别一段）；流式版仅对照文档，未真测。
	{ID: "qwen-audio-3.1-asr-flash", Title: "Qwen-Audio 3.1 语音识别（整段）",
		Description: "整段语音识别（Unary）：送一段录音，出全文。收 16 kHz 单声道语音。可指定 59 种语种或自动识别；" +
			"自定义热词最多 2000 个；能分说话人（开了分说话人时语种提示不生效）。真测过。"},
	{ID: "qwen-audio-3.1-asr-flash-streaming", Title: "Qwen-Audio 3.1 实时语音识别",
		Description: "实时语音识别（Duplex，也能整段 Unary）：边说边出原文字幕。收 16 kHz 单声道语音。" +
			"可指定 30 种语种或自动识别；自定义热词最多 2000 个；不能分说话人。仅对照文档，未真测。"},
}

func (Driver) ChannelConfig(m contract.ChannelModel) (json.RawMessage, error) {
	if m.API != "" {
		return nil, fmt.Errorf("dashscope: api %q is not selectable (the interface is chosen by model name)", m.API)
	}
	ep := m.Endpoint
	if ep == "" {
		ep = endpointAuto
	}
	return json.Marshal(config{Model: m.Model, Endpoint: ep, APIKey: m.APIKey})
}

// 语种表：百炼实时翻译文档「支持的语种」（https://platform.qianwenai.com/docs/developer-guides/speech/realtime-translation.md，
// 英文版 docs.qwencloud.com 同一张表，2026-12-10 取）。表里的代码「可用于指定源语种与目标语种」，
// 输出模态一栏标「音频+文本」的 29 种能出译音，标「文本」的 31 种只能只出文本。

// liveTargets 是能出「译文 + 译音」的目标语种。
var liveTargets = []string{
	"zh", "en", "ja", "ko", "fr", "de", "es", "pt", "it", "ru", "ar", "th", "vi", "id", "ms", "fil",
	"tr", "hi", "ur", "fa", "he", "nl", "pl", "cs", "sv", "da", "nb", "fi", "is",
}

// liveTextOnly 是只能只出文本的 31 种。
var liveTextOnly = []string{
	"yue", "el", "af", "ast", "be", "bg", "bn", "bs", "ca", "ceb", "et", "gl", "gu", "hr", "hu", "jv",
	"kk", "kn", "ky", "lv", "mk", "ml", "mr", "pa", "ro", "sk", "sl", "sw", "tg", "az", "uk",
}

// liveTextTargets 是只出文本（modality=text）时能翻成的全部目标语种。
var liveTextTargets = slices.Concat(liveTargets, liveTextOnly)

// liveSources 是 3.5 能指定的源语种：整张表。
var liveSources = liveTextTargets
