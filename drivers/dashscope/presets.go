package dashscope

import (
	"encoding/json"
	"slices"

	"github.com/w23x0/Vox/contract"
)

// Vendor / Presets 实现 contract.Presetter：桌面 App 只拿着用户填的百炼密钥问内核「能建出哪些模型」，
// 不用知道百炼有哪些模型、配置怎么写。地域用 auto，按密钥自动识别（见 region.go）。
func (Driver) Vendor() contract.Vendor {
	return contract.Vendor{ID: "dashscope", Name: "阿里云百炼", KeyEnv: defaultKeyEnv}
}

func (Driver) Presets(apiKey string) []contract.Preset {
	cfg := func(model string) json.RawMessage {
		b, _ := json.Marshal(config{Model: model, Endpoint: endpointAuto, APIKey: apiKey})
		return b
	}
	return []contract.Preset{
		// 3.8 效果更好，但只能自动识别源语种；要指定源语种时只能用 3.5。
		{Name: "livetranslate", Title: "通义千问 3.8 实时翻译", Config: cfg("qwen3.8-livetranslate-flash-realtime")},
		{Name: "livetranslate-src", Title: "通义千问 3.5 实时翻译（可指定源语种）", Config: cfg("qwen3.5-livetranslate-flash-realtime")},
	}
}

// liveTargets 是实时翻译能出「译文 + 译音」的语种（百炼实时翻译文档「支持的语种」表，2026-11）。
// 只出文本的另外 31 种不列：调用方声明的是译音能力，Spec 里也只有一种输出形态。
var liveTargets = []string{
	"zh", "en", "ja", "ko", "fr", "de", "es", "pt", "it", "ru", "ar", "th", "vi", "id", "ms", "fil",
	"tr", "hi", "ur", "fa", "he", "nl", "pl", "cs", "sv", "da", "nb", "fi", "is",
}

// liveSources 是 3.5 能指定的源语种：上面那些加粤语（同一张表）。
var liveSources = slices.Concat(liveTargets, []string{"yue"})
