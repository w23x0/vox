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
		Models: []contract.KnownModel{
			// 3.8 效果更好，但只能自动识别源语种；要指定源语种时只能用 3.5。
			{ID: "qwen3.8-livetranslate-flash-realtime", Title: "通义千问 3.8 实时翻译"},
			{ID: "qwen3.5-livetranslate-flash-realtime", Title: "通义千问 3.5 实时翻译（可指定源语种）"},
			{ID: defaultModel, Title: "通义千问 Flash"}, // 文本对话，仅对照文档，未真测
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

// liveTargets 是实时翻译能出「译文 + 译音」的语种（百炼实时翻译文档「支持的语种」表，2026-11）。
// 只出文本的另外 31 种不列：调用方声明的是译音能力，Spec 里也只有一种输出形态。
var liveTargets = []string{
	"zh", "en", "ja", "ko", "fr", "de", "es", "pt", "it", "ru", "ar", "th", "vi", "id", "ms", "fil",
	"tr", "hi", "ur", "fa", "he", "nl", "pl", "cs", "sv", "da", "nb", "fi", "is",
}

// liveSources 是 3.5 能指定的源语种：上面那些加粤语（同一张表）。
var liveSources = slices.Concat(liveTargets, []string{"yue"})
