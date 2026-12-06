package openai

import (
	"encoding/json"

	"github.com/w23x0/Vox/contract"
)

// Vendor / Presets 实现 contract.Presetter（见 contract/preset.go）。**仅对照文档，未真测。**
func (Driver) Vendor() contract.Vendor {
	return contract.Vendor{ID: "openai", Name: "OpenAI", KeyEnv: defaultKeyEnv}
}

func (Driver) Presets(apiKey string) []contract.Preset {
	b, _ := json.Marshal(config{Model: "gpt-realtime-translate", APIKey: apiKey})
	return []contract.Preset{{Name: "translate", Title: "GPT 实时翻译", Config: b}}
}
