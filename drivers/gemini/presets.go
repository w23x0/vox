package gemini

import (
	"encoding/json"

	"github.com/w23x0/Vox/contract"
)

// Vendor / Presets 实现 contract.Presetter（见 contract/preset.go）。**仅对照文档，未真测。**
// 环境变量只报 GEMINI_API_KEY：Open 时还会退回 GOOGLE_API_KEY，这里只给应用一个名字展示。
func (Driver) Vendor() contract.Vendor {
	return contract.Vendor{ID: "gemini", Name: "Google Gemini", KeyEnv: "GEMINI_API_KEY"}
}

func (Driver) Presets(apiKey string) []contract.Preset {
	b, _ := json.Marshal(config{Model: "gemini-4-live-translate", APIKey: apiKey})
	return []contract.Preset{{Name: "translate", Title: "Gemini 实时翻译", Config: b}}
}
