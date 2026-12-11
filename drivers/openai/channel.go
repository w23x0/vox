package openai

import (
	"encoding/json"
	"fmt"

	"github.com/w23x0/Vox/contract"
)

// Channel / ChannelConfig 实现 contract.Channeler（见 contract/channel.go）。**仅对照文档，未真测。**
// 自定义地址（Ollama、vLLM、第三方兼容服务）也走这个协议：模型名里看不出接口类型时，由用户选 api。
func (Driver) Channel() contract.ChannelInfo {
	return contract.ChannelInfo{
		Name: "OpenAI", Endpoint: defaultEndpoint, KeyEnv: defaultKeyEnv,
		APIs: []contract.Choice{
			{ID: apiChat, Title: "Chat Completions（文本）"},
			{ID: apiRealtime, Title: "Realtime（实时对话）"},
			{ID: apiTranslation, Title: "Realtime Translations（实时翻译）"},
		},
		Models: knownModels,
	}
}

// knownModels 是官方地址上的已知模型，内置渠道模板带上它们；Description 也是各模型 Spec.Description 的唯一出处。
var knownModels = []contract.KnownModel{
	{ID: "gpt-realtime-translate", Title: "GPT 实时翻译",
		Description: "实时语音翻译（Duplex，/v1/realtime/translations）：边听边出译音和译文字幕。收发都是 24 kHz 单声道。" +
			"源语种自动识别、不能指定；官方没给目标语种表；不能选音色；不能只出字幕（只开字幕也会生成译音，可能按语音计费）。" +
			"仅对照文档，未真测。"},
}

func (Driver) ChannelConfig(m contract.ChannelModel) (json.RawMessage, error) {
	switch m.API {
	case "", apiChat, apiRealtime, apiTranslation:
	default:
		return nil, fmt.Errorf("openai: unknown api %q (want chat, realtime or translation)", m.API)
	}
	return json.Marshal(config{Model: m.Model, Endpoint: m.Endpoint, APIKey: m.APIKey, API: m.API})
}
