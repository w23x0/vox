package dashscope

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/w23x0/Vox/contract"
)

// Channel / ChannelConfig 实现 contract.Channeler：应用让用户配「渠道 → 模型」（现在是 app/channel），
// 不用知道百炼的配置怎么写。地址留空时用 auto，按密钥自动识别北京站 / 国际站（见 region.go）。
func (Driver) Channel() contract.ChannelInfo {
	return contract.ChannelInfo{
		Name: "阿里云百炼", Endpoint: defaultEndpoint, KeyEnv: defaultKeyEnv,
		Models: []contract.KnownModel{
			// 3.8 效果更好，但只能自动识别源语种；要指定源语种时只能用 3.5。
			{ID: "qwen3.8-livetranslate-flash-realtime", Title: "通义千问 3.8 实时翻译"},
			{ID: "qwen3.5-livetranslate-flash-realtime", Title: "通义千问 3.5 实时翻译（可指定源语种）"},
			{ID: defaultModel, Title: "通义千问 Flash"}, // 文本对话，仅对照文档，未真测
			// 语音识别（contract.Transcribe）。整段版真测过（Unary，手动提交一段识别一段）；流式版仅对照文档，未真测。
			{ID: "qwen-audio-3.1-asr-flash", Title: "Qwen-Audio 3.1 语音识别（整段）"},
			{ID: "qwen-audio-3.1-asr-flash-streaming", Title: "Qwen-Audio 3.1 实时语音识别"},
		},
	}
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
