package contract

import (
	"encoding/json"
	"sort"
)

// 「渠道」：一个协议（driver）+ 地址 + 密钥，下面挂若干模型。应用（比如桌面 App）让用户配渠道，
// 同一个 driver 可以配任意多个渠道（不同地址、不同账号）。
//
// 应用不该知道各家的 profile 配置怎么写，于是由 driver 声明：它当渠道用时叫什么、官方地址在哪、
// 有哪些已知模型（应用拿来当内置渠道的模板），以及怎么把「地址 + 密钥 + 模型名」拼成自己的配置（ChannelConfig）。
// 模型能做什么不在这里声明，仍以 Open 之后 Spec 里的声明为准。
//
// 这是 Driver 的可选接口：只给对接模型服务商接口的 driver 实现（echo、node 这类不实现）。

// ChannelInfo 描述一个协议，给人看，也给应用当内置渠道的模板。
type ChannelInfo struct {
	Name     string `json:"name"`     // 给人看的名字，如「阿里云百炼」；也是内置渠道的缺省名字
	Endpoint string `json:"endpoint"` // 官方地址，界面上当「地址留空时用什么」的提示
	// KeyEnv 是应用里没填密钥、地址留空时 driver 退回读取的环境变量（开发期从 .env 导入），只给界面说明密钥来源。空 = 不读。
	KeyEnv string `json:"keyEnv,omitempty"`
	// APIs 是同一协议下可选的接口类型（如 OpenAI 的 Chat / Realtime / 实时翻译）。空 = 不用选。
	// 不选时 driver 按模型名判断；判断不出来（比如兼容服务的模型名）时让用户选。
	APIs []Choice `json:"apis,omitempty"`
	// Models 是官方地址上的已知模型，内置渠道模板带上它们。
	Models []KnownModel `json:"models,omitempty"`
}

// Choice 是一个可选项。
type Choice struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// KnownModel 是一个已知模型。
type KnownModel struct {
	ID    string `json:"id"`    // 厂商的模型名
	Title string `json:"title"` // 给人看的名字，如「通义千问 3.8 实时翻译」
	// Description 写清这个模型能做什么：输入输出、调用方式、语种、值得一提的功能和限制、有没有真测过。
	// 中文、简短，给 App 用户和插件作者看。各家模型差异很大，按能力分类说不清，所以逐个写。
	// 这是描述唯一的出处：driver 打开模型时用 DescribeKnown 从同一张表取出来填进 Spec.Description。
	Description string `json:"description,omitempty"`
}

// DescribeKnown 返回已知模型表里 id 的描述（精确匹配模型名），没有就返回空。
// 用户在自定义地址上手填的模型名不在表里，描述留空，界面上只显示能力声明。
func DescribeKnown(models []KnownModel, id string) string {
	for _, m := range models {
		if m.ID == id {
			return m.Description
		}
	}
	return ""
}

// ChannelModel 是渠道下的一个模型，交给 ChannelConfig 拼成 profile 配置。
type ChannelModel struct {
	Endpoint string // 空 = 官方地址
	// APIKey 空 = 应用里没填。driver 按自己的规则处理：官方地址退回读环境变量，自定义地址可能不鉴权（本机服务）。
	APIKey string
	Model  string
	API    string // ChannelInfo.APIs 里的 ID；空 = 按模型名判断
}

// Channeler 是 Driver 的可选接口，见上。
type Channeler interface {
	Channel() ChannelInfo
	// ChannelConfig 拼出交给 Open 的配置。配置里含密钥：别打印、别序列化给前端。
	// 不支持的选项（比如这个协议没有可选的接口类型却给了 API）报错，不悄悄忽略。
	ChannelConfig(m ChannelModel) (json.RawMessage, error)
}

// NamedChanneler 是带 driver 名的 Channeler。
type NamedChanneler struct {
	Driver string
	Channeler
}

// Channelers 返回编进来的、实现了 Channeler 的 driver，按 driver 名排序。
func Channelers() []NamedChanneler {
	var out []NamedChanneler
	for _, n := range Drivers() {
		d, _ := Lookup(n)
		if c, ok := d.(Channeler); ok {
			out = append(out, NamedChanneler{Driver: n, Channeler: c})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Driver < out[j].Driver })
	return out
}
