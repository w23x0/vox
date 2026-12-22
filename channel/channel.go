// Package channel 是客户端的模型配置：渠道（协议 + 地址 + 密钥）→ 模型。各系统的客户端外壳和 voxpipe
// 都通过它读写配置，不各自实现一份。
//
// 一个渠道 = 一个协议（driver）+ 地址（空 = 官方地址）+ 一把密钥（可选，存在另一个文件里，见 store.go）
// + 一组模型名（可以手填任何名字）。同一个协议可以配多个渠道（不同地址、不同账号）。
//
// 每个「渠道 × 模型」变成租户里的一个 profile，名字是 "<渠道 ID>/<模型名>"。本机接口的 /v1/models 和外部工具
// 靠这个名字调用，所以渠道 ID 建好后不变；改名字只改给人看的 Name。
// 模型能做什么不在这里记，以 driver 打开后声明的 Spec 为准（流水线按它筛能做实时翻译的模型）。
package channel

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"

	// 编进哪些 driver 就有哪些协议可选：它们在 init 里注册，并通过 contract.Channeler 报上自己的渠道模板。
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/gemini" // 仅对照文档 / SDK，未真测
	_ "github.com/w23x0/Vox/drivers/openai" // 仅对照文档 / SDK，未真测
)

// Channel 是一个渠道。
type Channel struct {
	// ID 是稳定标识：profile 名的前缀、密钥文件里的键。建好后不变。
	ID       string  `json:"id"`
	Name     string  `json:"name"`               // 给人看，渠道之间不重名
	Driver   string  `json:"driver"`             // 协议，建好后不变
	Endpoint string  `json:"endpoint,omitempty"` // 空 = 官方地址
	Models   []Model `json:"models"`
}

// Model 是渠道下的一个模型。
type Model struct {
	ID    string `json:"id"`              // 厂商的模型名，渠道内不重复
	Title string `json:"title,omitempty"` // 给人看的名字，空 = 用模型名
	// API 是接口类型（协议声明了可选接口类型时才能填，见 contract.ChannelInfo.APIs），空 = driver 按模型名判断。
	API string `json:"api,omitempty"`
}

// Label 是模型给人看的名字。
func (m Model) Label() string {
	if m.Title != "" {
		return m.Title
	}
	return m.ID
}

// Protocol 是一个编进来的协议（driver），给界面「新建渠道」用。
type Protocol struct {
	Driver string `json:"driver"`
	contract.ChannelInfo
}

// Protocols 列出编进来的协议，按 driver 名排序。
func Protocols() []Protocol {
	var out []Protocol
	for _, c := range contract.Channelers() {
		out = append(out, Protocol{Driver: c.Driver, ChannelInfo: c.Channel()})
	}
	return out
}

func channeler(driver string) (contract.Channeler, bool) {
	d, ok := contract.Lookup(driver)
	if !ok {
		return nil, false
	}
	c, ok := d.(contract.Channeler)
	return c, ok
}

// FromTemplate 按协议的内置模板建渠道：官方地址、已知模型。ID 留空，由调用方定。
func FromTemplate(p Protocol) Channel {
	ch := Channel{Name: p.Name, Driver: p.Driver, Models: []Model{}}
	for _, m := range p.Models {
		ch.Models = append(ch.Models, Model{ID: m.ID, Title: m.Title})
	}
	return ch
}

// Defaults 是第一次启动（还没有渠道文件）时的渠道：每个内置协议按模板建一个，ID 就是 driver 名。
func Defaults() []Channel {
	var out []Channel
	for _, p := range Protocols() {
		ch := FromTemplate(p)
		ch.ID = p.Driver
		out = append(out, ch)
	}
	return out
}

// ProfileName 是「渠道 × 模型」在租户里的 profile 名，也是通过本机接口调用时的模型名。
func ProfileName(channelID, model string) string { return channelID + "/" + model }

// NewID 给新渠道起 ID：名字里的英文、数字（如「Ollama 本机」→ ollama），取不出来就用 driver 名；
// 被占了就加 -2、-3……。
func NewID(name, driver string, taken func(string) bool) string {
	base := slug(name)
	if base == "" {
		base = driver
	}
	id := base
	for n := 2; taken(id); n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}

func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
		case r == ' ' || r == '-' || r == '_' || r == '.':
			dash = true
		}
	}
	return b.String()
}

// Normalize 去掉首尾空白、补上空的模型列表，返回整理后的副本。
func (c Channel) Normalize() Channel {
	c.Name, c.Endpoint = strings.TrimSpace(c.Name), strings.TrimSpace(c.Endpoint)
	ms := make([]Model, 0, len(c.Models))
	for _, m := range c.Models {
		ms = append(ms, Model{ID: strings.TrimSpace(m.ID), Title: strings.TrimSpace(m.Title), API: strings.TrimSpace(m.API)})
	}
	c.Models = ms
	return c
}

// Validate 检查一组渠道：ID、名字不重复，协议编进来了，地址像个地址，模型名不空、渠道内不重复，接口类型是协议声明过的。
func Validate(chs []Channel) error {
	ids, names := map[string]bool{}, map[string]bool{}
	for _, c := range chs {
		switch {
		case c.ID == "" || strings.ContainsAny(c.ID, "/ \t\n"):
			return fmt.Errorf("渠道 ID %q 不能为空，也不能含 / 或空白", c.ID)
		case ids[c.ID]:
			return fmt.Errorf("渠道 ID %q 重复", c.ID)
		case c.Name == "":
			return errors.New("渠道名字不能为空")
		case names[c.Name]:
			return fmt.Errorf("已经有叫「%s」的渠道了", c.Name)
		}
		ids[c.ID], names[c.Name] = true, true
		ch, ok := channeler(c.Driver)
		if !ok {
			return fmt.Errorf("渠道「%s」：这个版本没有编进协议 %q", c.Name, c.Driver)
		}
		if c.Endpoint != "" {
			u, err := url.Parse(c.Endpoint)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("渠道「%s」：地址 %q 要像 https://host/路径 这样（留空 = 官方地址）", c.Name, c.Endpoint)
			}
		}
		apis := ch.Channel().APIs
		seen := map[string]bool{}
		for _, m := range c.Models {
			switch {
			case m.ID == "":
				return fmt.Errorf("渠道「%s」：模型名不能为空", c.Name)
			case seen[m.ID]:
				return fmt.Errorf("渠道「%s」：模型 %s 重复", c.Name, m.ID)
			case m.API != "" && !slices.ContainsFunc(apis, func(a contract.Choice) bool { return a.ID == m.API }):
				return fmt.Errorf("渠道「%s」：模型 %s 的接口类型 %q 不受支持", c.Name, m.ID, m.API)
			}
			seen[m.ID] = true
		}
	}
	return nil
}

// Entry 是一个「渠道 × 模型」，顺序 = 渠道顺序、渠道内模型顺序（流水线自动选模型时靠前的优先）。
type Entry struct {
	Profile     string `json:"profile"`
	Model       string `json:"model"`       // 厂商的模型名
	Channel     string `json:"channel"`     // 渠道 ID
	ChannelName string `json:"channelName"` // 渠道名
	Title       string `json:"title"`       // 模型给人看的名字
	// Unavailable 说明为什么打不开（没填密钥……），这时它不在租户里；空 = 已变成 profile。
	Unavailable string `json:"unavailable,omitempty"`
}

// Build 把渠道变成租户 profile。keys 按渠道 ID 给出，密钥只在内存里传给 driver。
//
// 每个模型先用 driver 单独打开一次：打不开的（没填密钥、配置不对）不交给租户，原因记在 Entry 里，
// 免得一个渠道的问题让整份配置换不上（engine.Tenant.Replace 是整体换）。
// 没填密钥时 driver 按自己的规则处理：官方地址退回读环境变量（开发用），自定义地址可以不鉴权（本机服务）。
func Build(chs []Channel, keys map[string]string) (map[string]engine.Profile, []Entry) {
	profiles := map[string]engine.Profile{}
	var entries []Entry
	for _, ch := range chs {
		c, ok := channeler(ch.Driver)
		for _, m := range ch.Models {
			e := Entry{Profile: ProfileName(ch.ID, m.ID), Model: m.ID, Channel: ch.ID, ChannelName: ch.Name, Title: m.Label()}
			if !ok {
				e.Unavailable = "这个版本没有编进协议 " + ch.Driver
				entries = append(entries, e)
				continue
			}
			key := keys[ch.ID]
			cfg, err := c.ChannelConfig(contract.ChannelModel{Endpoint: ch.Endpoint, APIKey: key, Model: m.ID, API: m.API})
			if err == nil {
				d, _ := contract.Lookup(ch.Driver)
				_, err = d.Open(cfg)
			}
			switch {
			case err != nil && key == "":
				e.Unavailable = "未填写密钥"
			case err != nil:
				// 驱动的报错写给开发者看，前面先说用户能做什么。
				e.Unavailable = "这个渠道的协议用不了这个模型名，请检查有没有写错（" + err.Error() + "）"
			default:
				profiles[e.Profile] = engine.Profile{Driver: ch.Driver, Config: cfg}
			}
			entries = append(entries, e)
		}
	}
	return profiles, entries
}

// ErrNoModel：没有渠道配了这个模型，或者配了但都打不开。
var ErrNoModel = errors.New("模型用不了")

// Pick 按模型名找一个能用的 Entry，多个渠道有同名模型时取排在前面的。
// 找不到就报错，不换成别的模型。
func Pick(entries []Entry, model string) (Entry, error) {
	var why string
	for _, e := range entries {
		if e.Model != model {
			continue
		}
		if e.Unavailable == "" {
			return e, nil
		}
		if why == "" {
			why = "渠道「" + e.ChannelName + "」" + e.Unavailable
		}
	}
	if why == "" {
		why = "没有渠道配置了它，请在 Vox 里添加"
	}
	return Entry{}, fmt.Errorf("%w：%s（%s）", ErrNoModel, model, why)
}
