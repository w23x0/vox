package contract

import (
	"encoding/json"
	"sort"
)

// 「给我一家厂商的密钥，能建出哪些模型」。
//
// 应用（比如桌面 App）不该知道某家厂商有哪些模型、配置怎么写；它只拿着用户填的密钥问内核。
// 于是由 driver 声明：它对应哪家厂商（Vendor），以及只凭一把密钥就能直接用的 profile 配置（Presets）。
// 应用把这些配置原样交给 engine 建租户，再按 Spec 里声明的能力挑模型。
//
// 这是 Driver 的可选接口：只给需要密钥、而且有「开箱即用」模型的 driver 实现（echo 这类不用实现）。

// Vendor 描述 driver 背后的厂商，给人看。
type Vendor struct {
	ID   string `json:"id"`   // 稳定标识，应用拿它当钥匙串里的条目名，一般就是 driver 名
	Name string `json:"name"` // 给人看的名字，如「阿里云百炼」
	// KeyEnv 是没有在应用里填密钥时退回读取的环境变量（开发期从 .env 导入）。空 = 不读环境变量。
	KeyEnv string `json:"key_env,omitempty"`
}

// Preset 是一份开箱即用的 profile 配置。
type Preset struct {
	Name   string          `json:"name"`   // driver 内唯一，应用会拼成 "<driver>/<name>" 作 profile 名
	Title  string          `json:"title"`  // 给人看的名字，如「通义千问 3.8 实时翻译」
	Config json.RawMessage `json:"config"` // 交给 Driver.Open 的配置，已含密钥：别打印、别序列化给前端
}

// Presetter 是 Driver 的可选接口，见上。
type Presetter interface {
	Vendor() Vendor
	// Presets 用 apiKey 生成配置。apiKey 只放进返回的 Config，driver 不留副本。
	Presets(apiKey string) []Preset
}

// Presetters 返回编进来的、实现了 Presetter 的 driver，按 driver 名排序。
func Presetters() []NamedPresetter {
	var out []NamedPresetter
	for _, n := range Drivers() {
		d, _ := Lookup(n)
		if p, ok := d.(Presetter); ok {
			out = append(out, NamedPresetter{Driver: n, Presetter: p})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Driver < out[j].Driver })
	return out
}

// NamedPresetter 是带 driver 名的 Presetter。
type NamedPresetter struct {
	Driver string
	Presetter
}
