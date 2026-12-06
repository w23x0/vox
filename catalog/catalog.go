// Package catalog 是内核的模型目录：各家模型叫什么、能干什么、上下文多长、怎么计价。
//
// 用途：
//   - 兼容接口的 /v1/models 列模型；
//   - 计费/额度钩子查价格（contract.Usage 按计价项拆开报用量，见 QuantityOf / Price.CostUsage）；
//   - App 显示「这个模型能干什么」（Kind、Realtime、输入输出模态、能力标记）。
//
// 数据来自三层，由 Build 合并成一份精简快照（snapshot.json），go:embed 进二进制，离线可用：
//
//	models.dev        模型清单、名称、模态、上下文/输出上限、能力、token 单价（基底）
//	LiteLLM 价格表    补 models.dev 没有的：实时/ASR/TTS/生图模型条目，以及按秒、按字符、按张等非 token 计价项
//	补充表（vox）     我们自己核对过的阿里云实时模型（livetranslate、实时 ASR/TTS、omni-realtime……），优先级最高
//
// 合并规则的细节写在 build.go 顶部。运行时想要新数据就调 Build 重新拉取（可选），拿到的 *Catalog
// 可以 Encode 落盘缓存、下次用 Load 读回；Default 永远是编译进来的那份快照。
package catalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

//go:generate go run ./internal/gen -o snapshot.json

// Kind 是模型的主要用途。和 Realtime（交互形态）、Input/Output（模态）正交：
// gpt-realtime 是 KindChat + Realtime + 音频进出；qwen3-asr-flash-realtime 是 KindASR + Realtime。
type Kind string

const (
	KindChat      Kind = "chat"      // 生成文本（可以是多模态输入、甚至音频输出的对话模型）
	KindASR       Kind = "asr"       // 语音识别：音频 → 文本
	KindTTS       Kind = "tts"       // 语音合成：文本 → 音频
	KindTranslate Kind = "translate" // 语音翻译（实时同传类），输出译文文本和/或译文语音
	KindImage     Kind = "image"     // 生图 / 改图
	KindVideo     Kind = "video"     // 生视频
	KindEmbedding Kind = "embedding"
	KindRerank    Kind = "rerank"
)

// 模态名。保持 models.dev 的写法。
const (
	Text  = "text"
	Image = "image"
	Audio = "audio"
	Video = "video"
	PDF   = "pdf"
)

// Model 是目录里的一条模型。只收 Vox 用得到的字段，零值字段在快照里省略。
type Model struct {
	Provider string `json:"provider"` // Provider.ID
	ID       string `json:"id"`       // 调 API 时传的模型名
	Name     string `json:"name,omitempty"`
	Family   string `json:"family,omitempty"`

	Kind     Kind     `json:"kind"`
	Realtime bool     `json:"realtime,omitempty"` // 长连接双工会话（WebSocket/WebRTC），对应 contract.Duplex
	Input    []string `json:"input,omitempty"`    // 输入模态
	Output   []string `json:"output,omitempty"`   // 输出模态

	Context   int64 `json:"context,omitempty"`    // 上下文窗口（token）
	MaxInput  int64 `json:"max_input,omitempty"`  // 单次最大输入（token），没单独声明时为 0
	MaxOutput int64 `json:"max_output,omitempty"` // 单次最大输出（token）

	Tools            bool `json:"tools,omitempty"`             // 支持函数调用
	Reasoning        bool `json:"reasoning,omitempty"`         // 推理/思考模型
	StructuredOutput bool `json:"structured_output,omitempty"` // 支持 JSON Schema 约束输出
	OpenWeights      bool `json:"open_weights,omitempty"`

	Knowledge string `json:"knowledge,omitempty"` // 知识截止，YYYY-MM[-DD]
	Released  string `json:"released,omitempty"`  // 发布日期
	Status    string `json:"status,omitempty"`    // "" | "beta" | "alpha" | "deprecated"

	Price *Price `json:"price,omitempty"` // nil = 目录里没有价格

	Sources []string `json:"sources"` // 贡献过数据的来源：models.dev / litellm / vox
	Note    string   `json:"note,omitempty"`
}

// Key 是 "provider/id"，目录内唯一。
func (m *Model) Key() string { return m.Provider + "/" + m.ID }

// Can 报告模型是否接受某种输入模态。
func (m *Model) Can(inputModality string) bool { return has(m.Input, inputModality) }

// Emits 报告模型是否产出某种输出模态。
func (m *Model) Emits(outputModality string) bool { return has(m.Output, outputModality) }

// Provider 是一家模型服务商（同一家的不同地域/站点算不同 Provider，例如 alibaba 与 alibaba-cn：
// 价格、币种、在售模型都不一样）。
type Provider struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	API  string   `json:"api,omitempty"` // OpenAI 兼容接口的 base URL（有的话）
	Doc  string   `json:"doc,omitempty"`
	Env  []string `json:"env,omitempty"` // 惯用的 API Key 环境变量名
}

// SourceInfo 记录快照用到的一个上游。
type SourceInfo struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	Fetched string `json:"fetched,omitempty"` // RFC 3339
}

// Catalog 是一份只读的模型目录。并发安全（构建后不再修改）。
// 查询返回的 Model 是值拷贝，但其中的 Price（含 Rates map）与目录共享，调用方不要修改。
type Catalog struct {
	Generated string       `json:"generated"` // RFC 3339
	Sources   []SourceInfo `json:"sources"`
	Providers []Provider   `json:"providers"`
	Models    []Model      `json:"models"`

	byKey  map[string]int   // "provider/id"（小写）→ Models 下标
	byID   map[string][]int // id（小写）→ 各家同名模型
	byProv map[string]int   // provider id → Providers 下标
}

//go:embed snapshot.json
var snapshot []byte

var defaultCatalog = sync.OnceValue(func() *Catalog {
	c, err := Load(bytes.NewReader(snapshot))
	if err != nil {
		panic("catalog: embedded snapshot is corrupt: " + err.Error())
	}
	return c
})

// Default 返回编译进二进制的快照。第一次调用时解析，之后共享同一份。
func Default() *Catalog { return defaultCatalog() }

// Load 从 JSON 读一份目录（Encode 的输出，或 snapshot.json）。
func Load(r io.Reader) (*Catalog, error) {
	var c Catalog
	if err := json.NewDecoder(r).Decode(&c); err != nil {
		return nil, fmt.Errorf("catalog: decode: %w", err)
	}
	c.index()
	return &c, nil
}

func (c *Catalog) index() {
	c.byKey = make(map[string]int, len(c.Models))
	c.byID = make(map[string][]int, len(c.Models))
	c.byProv = make(map[string]int, len(c.Providers))
	for i := range c.Providers {
		c.byProv[c.Providers[i].ID] = i
	}
	for i := range c.Models {
		m := &c.Models[i]
		c.byKey[strings.ToLower(m.Key())] = i
		id := strings.ToLower(m.ID)
		c.byID[id] = append(c.byID[id], i)
	}
}

// Lookup 按服务商和模型名精确查找（不区分大小写）。
func (c *Catalog) Lookup(provider, id string) (Model, bool) {
	i, ok := c.byKey[strings.ToLower(provider+"/"+id)]
	if !ok {
		return Model{}, false
	}
	return c.Models[i], true
}

// Find 按引用查模型。ref 可以是 "provider/id"，也可以是裸模型名——后者返回所有同名模型，
// 顺序同 Providers（第一方厂商在前），调用方通常取第一个。
// 注意 OpenRouter 式的 "vendor/model" 名不在本目录的命名空间里，会被当成 provider/id 解析。
func (c *Catalog) Find(ref string) []Model {
	if p, id, ok := strings.Cut(ref, "/"); ok {
		if m, ok := c.Lookup(p, id); ok {
			return []Model{m}
		}
	}
	idx := c.byID[strings.ToLower(ref)]
	out := make([]Model, len(idx))
	for i, j := range idx {
		out[i] = c.Models[j]
	}
	return out
}

// Provider 返回某个服务商的信息。
func (c *Catalog) Provider(id string) (Provider, bool) {
	i, ok := c.byProv[id]
	if !ok {
		return Provider{}, false
	}
	return c.Providers[i], true
}

// Filter 是 Select 的条件；零值字段表示不限。
type Filter struct {
	Provider string
	Kind     Kind
	Realtime *bool  // nil 不限
	Input    string // 必须接受的输入模态
	Output   string // 必须产出的输出模态
	Priced   bool   // 只要有单价的（排除无价格、以及只有「未核实」占位的）
	Current  bool   // 排除 deprecated
}

// Select 返回符合条件的模型，顺序与快照一致（按服务商、再按模型名）。
func (c *Catalog) Select(f Filter) []Model {
	var out []Model
	for i := range c.Models {
		m := &c.Models[i]
		switch {
		case f.Provider != "" && m.Provider != f.Provider,
			f.Kind != "" && m.Kind != f.Kind,
			f.Realtime != nil && m.Realtime != *f.Realtime,
			f.Input != "" && !m.Can(f.Input),
			f.Output != "" && !m.Emits(f.Output),
			f.Priced && (m.Price == nil || len(m.Price.Rates) == 0),
			f.Current && m.Status == "deprecated":
			continue
		}
		out = append(out, *m)
	}
	return out
}

// Encode 把目录写成快照格式：每个服务商、每个模型各占一行，便于 git diff 审阅。
func (c *Catalog) Encode(w io.Writer) error {
	var b strings.Builder
	line := func(v any) error {
		j, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b.Write(j)
		return nil
	}
	b.WriteString("{\n")
	fmt.Fprintf(&b, "%q: %q,\n", "generated", c.Generated)
	b.WriteString(`"sources": `)
	if err := line(c.Sources); err != nil {
		return err
	}
	b.WriteString(",\n\"providers\": [\n")
	for i := range c.Providers {
		if err := line(c.Providers[i]); err != nil {
			return err
		}
		if i < len(c.Providers)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("],\n\"models\": [\n")
	for i := range c.Models {
		if err := line(&c.Models[i]); err != nil {
			return err
		}
		if i < len(c.Models)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]\n}\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// sortModels 按 Providers 顺序、再按模型名排序，保证快照稳定。
func (c *Catalog) sortModels() {
	order := make(map[string]int, len(c.Providers))
	for i, p := range c.Providers {
		order[p.ID] = i
	}
	sort.SliceStable(c.Models, func(i, j int) bool {
		a, b := &c.Models[i], &c.Models[j]
		if a.Provider != b.Provider {
			return order[a.Provider] < order[b.Provider]
		}
		return a.ID < b.ID
	})
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
