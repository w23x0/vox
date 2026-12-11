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
		Models: []contract.KnownModel{
			{ID: "gemini-4-live-translate", Title: "Gemini 实时翻译"},
			{ID: "gemini-transcribe-live-1", Title: "Gemini Transcribe Live 1 实时语音识别"},
			{ID: "gemini-transcribe-1", Title: "Gemini Transcribe 1 语音识别（整段）"},
		},
	}
}

func (Driver) ChannelConfig(m contract.ChannelModel) (json.RawMessage, error) {
	if m.API != "" {
		return nil, fmt.Errorf("gemini: api %q is not selectable (translation is chosen by model name)", m.API)
	}
	return json.Marshal(config{Model: m.Model, Endpoint: m.Endpoint, APIKey: m.APIKey})
}
