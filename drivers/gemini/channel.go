package gemini

import (
	"encoding/json"
	"fmt"

	"github.com/w23x0/Vox/contract"
)

// Channel / ChannelConfig 实现 contract.Channeler（见 contract/channel.go）。**仅对照文档，未真测。**
// 环境变量只报 GEMINI_API_KEY：Open 时还会退回 GOOGLE_API_KEY，这里只给应用一个名字展示。
func (Driver) Channel() contract.ChannelInfo {
	return contract.ChannelInfo{
		Name: "Google Gemini", Endpoint: defaultEndpoint, KeyEnv: "GEMINI_API_KEY",
		Models: knownModels,
	}
}

// knownModels 是官方地址上的已知模型，内置渠道模板带上它们；Description 也是各模型 Spec.Description 的唯一出处。
var knownModels = []contract.KnownModel{
	{ID: "gemini-4-live-translate", Title: "Gemini 实时翻译",
		Description: "实时语音翻译（Duplex，Live API）：边听边出译音和字幕。收 16 kHz、出 24 kHz 单声道。" +
			"源语种自动识别，也可给 BCP-47 代码当识别提示；官方没给目标语种表；不给音色时模仿说话人的声音；不能只出字幕。" +
			"仅对照文档，未真测。"},
	{ID: "gemini-transcribe-live-1", Title: "Gemini Transcribe Live 1 实时语音识别",
		Description: "实时语音识别（Duplex，Live API）：边说边出原文字幕。收 16 kHz 单声道。语种用 BCP-47 代码指定或自动识别；" +
			"自定义词最多 1000 个；不能分说话人。仅对照文档，未真测。"},
	{ID: "gemini-transcribe-1", Title: "Gemini Transcribe 1 语音识别（整段）",
		Description: "整段语音识别（Unary，Interactions API）：送一段录音，出全文。收 16 kHz 单声道。语种用 BCP-47 代码指定或自动识别；" +
			"自定义词最多 1000 个；能分说话人。请求带 store: false，录音转写不留在 Google 服务端。仅对照文档，未真测。"},
}

func (Driver) ChannelConfig(m contract.ChannelModel) (json.RawMessage, error) {
	if m.API != "" {
		return nil, fmt.Errorf("gemini: api %q is not selectable (translation is chosen by model name)", m.API)
	}
	return json.Marshal(config{Model: m.Model, Endpoint: m.Endpoint, APIKey: m.APIKey})
}
