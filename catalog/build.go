package catalog

// 合并规则
//
// 1. 收哪些服务商：只收 providers 表里列出的第一方服务商（Vox 会直连的）。provider ID 以 models.dev 的为准
//    （alibaba = 国际站/新加坡，alibaba-cn = 中国内地/北京）；models.dev 没有的（deepgram、elevenlabs）用
//    同名 ID，元数据写在 providers 表里。中转站、聚合商（openrouter 等）不收——它们的模型名和价格都是二手的。
//
// 2. 名字怎么对上：LiteLLM 的 litellm_provider 经 providers 表映射到 Vox provider（gemini → google、
//    dashscope → alibaba、moonshot → moonshotai……）；LiteLLM 的键去掉 "<litellm_provider>/" 前缀后，
//    和 models.dev 的模型 ID 做大小写不敏感的精确匹配。去前缀后仍含 "/" 的键（如
//    "low/1024-x-1024/gpt-image-1" 这种按画质/尺寸拆开的价格行）不收。同一模型在 LiteLLM 里有带前缀和不带前缀
//    两行时，取带前缀那行。不做模糊匹配（日期后缀、别名都不猜），对不上就当两个模型。
//
// 3. 以谁为准：
//    - 模型清单：models.dev 全收；LiteLLM 只补 models.dev 没有的「非对话」模型（实时、ASR、TTS、生图、生视频），
//      对话模型的清单以 models.dev 为准（LiteLLM 里大量带日期的旧快照不搬）。
//    - 名称、模态、上下文/输出上限、能力标记、日期：models.dev 为准；models.dev 缺的（0/空）用 LiteLLM 补。
//    - 价格：models.dev 有 cost 就以它为基础价，LiteLLM 只补 models.dev 没有的计价项（按秒、按字符、按张、
//      音频 token……），Source 记为 "models.dev+litellm"；models.dev 没有 cost 才整份用 LiteLLM 的。
//      两边都只取标准价：models.dev 的 experimental.modes（fast/flex）、LiteLLM 的 *_batches/_flex/_priority 不收。
//    - 补充表（supplement.go，人工核对）优先级最高：按 provider/id 覆盖，非零字段逐个覆盖；Price 整份替换
//      （不和上游的计价项混拼，免得一个模型的价格来自两个口径）。
//
// 4. 币种：models.dev 与 LiteLLM 都是美元（models.dev 对 alibaba-cn 也是按汇率折成美元的）。补充表按官方
//    原币种记录：中国内地站人民币，国际站美元。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	ModelsDevURL = "https://models.dev/api.json"
	LiteLLMURL   = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
)

// providerSpec 是收录的服务商：Vox ID（= models.dev ID）、对应的 LiteLLM provider，以及 models.dev 没有时的元数据。
type providerSpec struct {
	id      string
	litellm string   // "" = LiteLLM 不单独区分这一家（例如 alibaba-cn）
	meta    Provider // models.dev 没有这家时才用
}

// providers 的顺序就是快照里的顺序，也是 Find 返回同名模型的先后。
var providers = []providerSpec{
	{id: "openai", litellm: "openai"},
	{id: "anthropic", litellm: "anthropic"},
	{id: "google", litellm: "gemini"},
	{id: "alibaba", litellm: "dashscope"},
	{id: "alibaba-cn"},
	{id: "deepseek", litellm: "deepseek"},
	{id: "xai", litellm: "xai"},
	{id: "mistral", litellm: "mistral"},
	{id: "moonshotai", litellm: "moonshot"},
	{id: "moonshotai-cn"},
	{id: "zhipuai"},
	{id: "zai", litellm: "zai"},
	{id: "minimax", litellm: "minimax"},
	{id: "minimax-cn"},
	{id: "volcengine", litellm: "volcengine"},
	{id: "groq", litellm: "groq"},
	{id: "deepgram", litellm: "deepgram", meta: Provider{
		ID: "deepgram", Name: "Deepgram", Doc: "https://developers.deepgram.com/docs/models-languages-overview",
		Env: []string{"DEEPGRAM_API_KEY"}}},
	{id: "elevenlabs", litellm: "elevenlabs", meta: Provider{
		ID: "elevenlabs", Name: "ElevenLabs", Doc: "https://elevenlabs.io/docs/models",
		Env: []string{"ELEVENLABS_API_KEY"}}},
}

// Options 控制 Build。零值即可用。
type Options struct {
	Client       *http.Client // nil = http.DefaultClient（建议调用方自带超时）
	ModelsDevURL string       // 空 = ModelsDevURL
	LiteLLMURL   string       // 空 = LiteLLMURL
	Now          func() time.Time
}

// Stats 是一次 Build 的统计，生成器打印给人看。
type Stats struct {
	ModelsDev        int            // 收录的 models.dev 模型数
	LiteLLMMatched   int            // 合并进 models.dev 条目的 LiteLLM 行
	LiteLLMAdded     int            // LiteLLM 独有、新增的条目
	LiteLLMSkipped   int            // 解析失败的 LiteLLM 行
	SupplementAdded  int            // 补充表新增
	SupplementMerged int            // 补充表覆盖已有条目
	PerProvider      map[string]int // 每家最终模型数
}

const maxBody = 64 << 20

// Build 从两个线上来源拉数据、合并、叠上补充表，返回一份新目录。生成器和运行时刷新共用它。
func Build(ctx context.Context, opt Options) (*Catalog, Stats, error) {
	if opt.Client == nil {
		opt.Client = http.DefaultClient
	}
	if opt.ModelsDevURL == "" {
		opt.ModelsDevURL = ModelsDevURL
	}
	if opt.LiteLLMURL == "" {
		opt.LiteLLMURL = LiteLLMURL
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	md, err := fetch(ctx, opt.Client, opt.ModelsDevURL)
	if err != nil {
		return nil, Stats{}, err
	}
	mdAt := opt.Now().UTC().Format(time.RFC3339)
	ll, err := fetch(ctx, opt.Client, opt.LiteLLMURL)
	if err != nil {
		return nil, Stats{}, err
	}
	llAt := opt.Now().UTC().Format(time.RFC3339)
	c, st, err := Merge(md, ll, opt.Now())
	if err != nil {
		return nil, st, err
	}
	c.Sources = []SourceInfo{
		{Name: "models.dev", URL: opt.ModelsDevURL, Fetched: mdAt},
		{Name: "litellm", URL: opt.LiteLLMURL, Fetched: llAt},
		{Name: "vox", URL: "supplement.go"},
	}
	return c, st, nil
}

func fetch(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "vox-catalog")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalog: fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog: fetch %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("catalog: fetch %s: %w", url, err)
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("catalog: fetch %s: body larger than %d bytes", url, maxBody)
	}
	return b, nil
}

// Merge 把已下载的 models.dev 与 LiteLLM 原始 JSON 合并成目录（不联网，便于离线重放）。
func Merge(modelsDev, litellm []byte, now time.Time) (*Catalog, Stats, error) {
	st := Stats{PerProvider: map[string]int{}}
	c := &Catalog{Generated: now.UTC().Format(time.RFC3339)}

	var mdAll map[string]json.RawMessage
	if err := json.Unmarshal(modelsDev, &mdAll); err != nil {
		return nil, st, fmt.Errorf("catalog: models.dev: %w", err)
	}
	var llAll map[string]json.RawMessage
	if err := json.Unmarshal(litellm, &llAll); err != nil {
		return nil, st, fmt.Errorf("catalog: litellm: %w", err)
	}

	idx := map[string]int{} // 小写 provider/id → c.Models 下标
	add := func(m Model) {
		idx[strings.ToLower(m.Key())] = len(c.Models)
		c.Models = append(c.Models, m)
	}

	// 1. models.dev：基底。
	for _, ps := range providers {
		raw, ok := mdAll[ps.id]
		if !ok {
			if ps.meta.ID == "" {
				return nil, st, fmt.Errorf("catalog: models.dev has no provider %q and no fallback metadata", ps.id)
			}
			c.Providers = append(c.Providers, ps.meta)
			continue
		}
		var p mdProvider
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, st, fmt.Errorf("catalog: models.dev provider %s: %w", ps.id, err)
		}
		c.Providers = append(c.Providers, Provider{ID: ps.id, Name: p.Name, API: p.API, Doc: p.Doc, Env: p.Env})
		for _, mm := range p.Models {
			add(mm.toModel(ps.id))
			st.ModelsDev++
		}
	}

	// 2. LiteLLM：先按 Vox key 收齐（带前缀的行优先），再合并或新增。
	toVox := map[string]string{}
	for _, ps := range providers {
		if ps.litellm != "" {
			toVox[ps.litellm] = ps.id
		}
	}
	type llRow struct {
		e        llEntry
		prefixed bool
	}
	rows := map[string]llRow{}
	for key, raw := range llAll {
		if key == "sample_spec" {
			continue
		}
		var head struct {
			Provider string `json:"litellm_provider"`
		}
		if json.Unmarshal(raw, &head) != nil {
			st.LiteLLMSkipped++
			continue
		}
		vp, ok := toVox[head.Provider]
		if !ok {
			continue
		}
		id, prefixed := strings.CutPrefix(key, head.Provider+"/")
		if id == "" || strings.Contains(id, "/") {
			continue
		}
		var e llEntry
		if err := json.Unmarshal(raw, &e); err != nil {
			st.LiteLLMSkipped++
			continue
		}
		e.id = id
		k := strings.ToLower(vp + "/" + id)
		if old, dup := rows[k]; dup && old.prefixed && !prefixed {
			continue
		}
		rows[k] = llRow{e, prefixed}
	}
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		e := rows[k].e
		vp, _, _ := strings.Cut(k, "/")
		if i, ok := idx[k]; ok {
			e.mergeInto(&c.Models[i])
			st.LiteLLMMatched++
			continue
		}
		m, ok := e.toModel(vp, now)
		if !ok {
			continue
		}
		add(m)
		st.LiteLLMAdded++
	}

	// 3. 补充表：最高优先级。
	for _, s := range supplement {
		k := strings.ToLower(s.Key())
		if i, ok := idx[k]; ok {
			overlay(&c.Models[i], s)
			st.SupplementMerged++
			continue
		}
		s.Sources = []string{"vox"}
		add(s)
		st.SupplementAdded++
	}

	c.sortModels()
	for i := range c.Models {
		st.PerProvider[c.Models[i].Provider]++
	}
	c.index()
	return c, st, nil
}

// overlay 用补充表条目 s 覆盖 m：非零字段逐个覆盖，Price 整份替换。
func overlay(m *Model, s Model) {
	setS := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	setI := func(dst *int64, v int64) {
		if v != 0 {
			*dst = v
		}
	}
	setS(&m.Name, s.Name)
	setS(&m.Family, s.Family)
	if s.Kind != "" {
		m.Kind = s.Kind
	}
	m.Realtime = m.Realtime || s.Realtime
	if len(s.Input) > 0 {
		m.Input = s.Input
	}
	if len(s.Output) > 0 {
		m.Output = s.Output
	}
	setI(&m.Context, s.Context)
	setI(&m.MaxInput, s.MaxInput)
	setI(&m.MaxOutput, s.MaxOutput)
	m.Tools = m.Tools || s.Tools
	m.Reasoning = m.Reasoning || s.Reasoning
	m.StructuredOutput = m.StructuredOutput || s.StructuredOutput
	m.OpenWeights = m.OpenWeights || s.OpenWeights
	setS(&m.Knowledge, s.Knowledge)
	setS(&m.Released, s.Released)
	setS(&m.Status, s.Status)
	setS(&m.Note, s.Note)
	if s.Price != nil {
		m.Price = s.Price
	}
	m.Sources = appendSource(m.Sources, "vox")
}

func appendSource(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// ---- models.dev ----

type mdProvider struct {
	Name   string             `json:"name"`
	API    string             `json:"api"`
	Doc    string             `json:"doc"`
	Env    []string           `json:"env"`
	Models map[string]mdModel `json:"models"`
}

type mdModel struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Family           string `json:"family"`
	Type             string `json:"type"`
	Status           string `json:"status"`
	ToolCall         bool   `json:"tool_call"`
	Reasoning        bool   `json:"reasoning"`
	StructuredOutput bool   `json:"structured_output"`
	OpenWeights      bool   `json:"open_weights"`
	Knowledge        string `json:"knowledge"`
	ReleaseDate      string `json:"release_date"`
	Modalities       struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	Limit struct {
		Context int64 `json:"context"`
		Input   int64 `json:"input"`
		Output  int64 `json:"output"`
	} `json:"limit"`
	Cost *mdCost `json:"cost"`
}

type mdRates struct {
	Input       *float64 `json:"input"`
	Output      *float64 `json:"output"`
	CacheRead   *float64 `json:"cache_read"`
	CacheWrite  *float64 `json:"cache_write"`
	Reasoning   *float64 `json:"reasoning"`
	InputAudio  *float64 `json:"input_audio"`
	OutputAudio *float64 `json:"output_audio"`
}

type mdCost struct {
	mdRates
	Tiers []struct {
		mdRates
		Tier struct {
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"tier"`
	} `json:"tiers"`
	Over200k *mdRates `json:"context_over_200k"`
}

func (r *mdRates) rates() map[Meter]float64 {
	out := map[Meter]float64{}
	put := func(m Meter, v *float64) {
		if v != nil {
			out[m] = *v
		}
	}
	put(Input, r.Input)
	put(Output, r.Output)
	put(CacheRead, r.CacheRead)
	put(CacheWrite, r.CacheWrite)
	put(Reasoning, r.Reasoning)
	put(InputAudio, r.InputAudio)
	put(OutputAudio, r.OutputAudio)
	return out
}

func (mm *mdModel) toModel(provider string) Model {
	m := Model{
		Provider: provider, ID: mm.ID, Name: mm.Name, Family: mm.Family,
		Input: mm.Modalities.Input, Output: mm.Modalities.Output,
		Context: mm.Limit.Context, MaxInput: mm.Limit.Input, MaxOutput: mm.Limit.Output,
		Tools: mm.ToolCall, Reasoning: mm.Reasoning, StructuredOutput: mm.StructuredOutput,
		OpenWeights: mm.OpenWeights, Knowledge: mm.Knowledge, Released: mm.ReleaseDate,
		Status: mm.Status, Sources: []string{"models.dev"},
	}
	if m.Name == m.ID {
		m.Name = ""
	}
	m.Kind, m.Realtime = classifyModelsDev(mm.Type, mm.ID, m.Input, m.Output)
	if mm.Cost != nil {
		p := &Price{Currency: "USD", Rates: mm.Cost.rates(), Source: "models.dev"}
		for _, t := range mm.Cost.Tiers {
			if t.Tier.Type == "context" && t.Tier.Size > 0 {
				p.Tiers = append(p.Tiers, Tier{Above: t.Tier.Size, Rates: t.rates()})
			}
		}
		if len(p.Tiers) == 0 && mm.Cost.Over200k != nil {
			p.Tiers = []Tier{{Above: 200_000, Rates: mm.Cost.Over200k.rates()}}
		}
		if len(p.Rates) > 0 {
			m.Price = p
		}
	}
	return m
}

func classifyModelsDev(typ, id string, in, out []string) (Kind, bool) {
	lid := strings.ToLower(id)
	rt := typ == "realtime" || strings.Contains(lid, "realtime") || strings.Contains(lid, "-live")
	switch typ {
	case "image":
		return KindImage, rt
	case "video":
		return KindVideo, rt
	case "embedding":
		return KindEmbedding, rt
	case "reranking":
		return KindRerank, rt
	case "transcription":
		return KindASR, rt
	case "speech":
		return KindTTS, rt
	}
	if strings.Contains(lid, "translate") && rt {
		return KindTranslate, rt
	}
	only := func(list []string, s string) bool { return len(list) == 1 && list[0] == s }
	switch {
	case only(in, Audio) && only(out, Text):
		return KindASR, rt
	case only(in, Text) && only(out, Audio):
		return KindTTS, rt
	case len(out) > 0 && !has(out, Text) && has(out, Image):
		return KindImage, rt
	case len(out) > 0 && !has(out, Text) && has(out, Video):
		return KindVideo, rt
	}
	return KindChat, rt
}

// ---- LiteLLM ----

type llTier struct {
	Range      []float64 `json:"range"`
	Input      *float64  `json:"input_cost_per_token"`
	Output     *float64  `json:"output_cost_per_token"`
	CacheRead  *float64  `json:"cache_read_input_token_cost"`
	CacheWrite *float64  `json:"cache_creation_input_token_cost"`
}

type llEntry struct {
	id string

	Mode            string   `json:"mode"`
	MaxInputTokens  any      `json:"max_input_tokens"`
	MaxOutputTokens any      `json:"max_output_tokens"`
	DeprecationDate string   `json:"deprecation_date"`
	SupportedIn     []string `json:"supported_modalities"`
	SupportedOut    []string `json:"supported_output_modalities"`

	SupportsFunctionCalling bool `json:"supports_function_calling"`
	SupportsReasoning       bool `json:"supports_reasoning"`
	SupportsResponseSchema  bool `json:"supports_response_schema"`
	SupportsVision          bool `json:"supports_vision"`
	SupportsAudioInput      bool `json:"supports_audio_input"`
	SupportsAudioOutput     bool `json:"supports_audio_output"`
	SupportsPDFInput        bool `json:"supports_pdf_input"`

	InputPerToken       *float64 `json:"input_cost_per_token"`
	OutputPerToken      *float64 `json:"output_cost_per_token"`
	CacheRead           *float64 `json:"cache_read_input_token_cost"`
	CacheWrite          *float64 `json:"cache_creation_input_token_cost"`
	ReasoningPerToken   *float64 `json:"output_cost_per_reasoning_token"`
	InputAudioToken     *float64 `json:"input_cost_per_audio_token"`
	OutputAudioToken    *float64 `json:"output_cost_per_audio_token"`
	InputImageToken     *float64 `json:"input_cost_per_image_token"`
	InputPerSecond      *float64 `json:"input_cost_per_second"`
	InputAudioPerSecond *float64 `json:"input_cost_per_audio_per_second"`
	OutputPerSecond     *float64 `json:"output_cost_per_second"`
	InputVideoPerSecond *float64 `json:"input_cost_per_video_per_second"`
	OutputVideoPerSec   *float64 `json:"output_cost_per_video_per_second"`
	InputPerChar        *float64 `json:"input_cost_per_character"`
	OutputPerChar       *float64 `json:"output_cost_per_character"`
	OutputPerImage      *float64 `json:"output_cost_per_image"`
	InputPerRequest     *float64 `json:"input_cost_per_request"`

	TieredPricing []llTier `json:"tiered_pricing"`
}

// perM 把 LiteLLM 的「每 token/每字符」单价换成每 100 万，并抹掉浮点噪声（5e-08×1e6 = 0.049999…）。
func perM(v float64) float64 { return round(v * 1e6) }

func round(v float64) float64 {
	if v == 0 {
		return 0
	}
	// 保留 9 位有效数字。
	mag := math.Pow(10, 8-math.Floor(math.Log10(math.Abs(v))))
	return math.Round(v*mag) / mag
}

// price 把 LiteLLM 的计价字段换成 Vox 的计价项。kind 用来解释含义随模型类型变化的字段：
// output_cost_per_second 对生视频是「每秒视频」、对 TTS 是「每秒输出音频」、对 ASR 没有意义（LiteLLM
// 常把输入单价原样抄一份），所以按 kind 分别处理。
func (e *llEntry) price(kind Kind) *Price {
	r := map[Meter]float64{}
	put := func(m Meter, v *float64) {
		if v == nil {
			return
		}
		if m.Scale() == 1e6 {
			r[m] = perM(*v)
		} else {
			r[m] = round(*v)
		}
	}
	put(Input, e.InputPerToken)
	put(Output, e.OutputPerToken)
	put(CacheRead, e.CacheRead)
	put(CacheWrite, e.CacheWrite)
	put(Reasoning, e.ReasoningPerToken)
	put(InputAudio, e.InputAudioToken)
	put(OutputAudio, e.OutputAudioToken)
	put(InputImage, e.InputImageToken)
	put(InputAudioSecond, e.InputAudioPerSecond)
	if e.InputAudioPerSecond == nil {
		put(InputAudioSecond, e.InputPerSecond) // LiteLLM 的 input_cost_per_second 实际都是按输入音频时长
	}
	switch kind {
	case KindVideo:
		put(OutputVideoSecond, e.OutputPerSecond)
		if e.OutputPerSecond == nil {
			put(OutputVideoSecond, e.OutputVideoPerSec)
		}
	case KindASR:
	default:
		put(OutputAudioSecond, e.OutputPerSecond)
	}
	put(InputVideoSecond, e.InputVideoPerSecond)
	put(InputChar, e.InputPerChar)
	put(OutputChar, e.OutputPerChar)
	put(PerImage, e.OutputPerImage)
	put(PerRequest, e.InputPerRequest)

	p := &Price{Currency: "USD", Rates: r, Source: "litellm"}
	for i, t := range e.TieredPricing {
		tr := map[Meter]float64{}
		for m, v := range map[Meter]*float64{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite} {
			if v != nil {
				tr[m] = perM(*v)
			}
		}
		if len(t.Range) == 0 || len(tr) == 0 {
			continue
		}
		if i == 0 && t.Range[0] == 0 {
			// 第一档就是基础价（LiteLLM 有分档时常常不另写基础价）。
			for m, v := range tr {
				if _, ok := r[m]; !ok {
					r[m] = v
				}
			}
			continue
		}
		p.Tiers = append(p.Tiers, Tier{Above: int64(t.Range[0]), Rates: tr})
	}
	if len(r) == 0 {
		return nil
	}
	// 全是 0 的价格行（占位）当作没有价格。
	for _, v := range r {
		if v != 0 {
			return p
		}
	}
	return nil
}

func toInt(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

// mergeInto 把 LiteLLM 行合并到已有的 models.dev 条目：只补空缺，不覆盖。
func (e *llEntry) mergeInto(m *Model) {
	if m.MaxInput == 0 {
		m.MaxInput = toInt(e.MaxInputTokens)
	}
	if m.MaxOutput == 0 {
		m.MaxOutput = toInt(e.MaxOutputTokens)
	}
	lp := e.price(m.Kind)
	switch {
	case lp == nil:
	case m.Price == nil:
		m.Price = lp
	default:
		added := false
		for k, v := range lp.Rates {
			if _, ok := m.Price.Rates[k]; !ok {
				m.Price.Rates[k] = v
				added = true
			}
		}
		if added {
			m.Price.Source = "models.dev+litellm"
		}
	}
	m.Sources = appendSource(m.Sources, "litellm")
}

// classify 把 LiteLLM 的 mode 映射成 Kind；返回 false 表示这类模型不收（对话模型以 models.dev 为准，
// ocr/moderation/search 之类 Vox 用不到）。
func (e *llEntry) classify() (Kind, bool, bool) {
	lid := strings.ToLower(e.id)
	rt := strings.Contains(lid, "realtime") || strings.Contains(lid, "live")
	switch e.Mode {
	case "realtime":
		switch {
		case strings.Contains(lid, "translate"):
			return KindTranslate, true, true
		case strings.Contains(lid, "transcribe") || strings.Contains(lid, "whisper"):
			return KindASR, true, true
		}
		return KindChat, true, true
	case "audio_transcription":
		return KindASR, rt, true
	case "audio_speech":
		return KindTTS, rt, true
	case "image_generation", "image_edit":
		return KindImage, false, true
	case "video_generation":
		return KindVideo, false, true
	}
	return "", false, false
}

func (e *llEntry) toModel(provider string, now time.Time) (Model, bool) {
	kind, rt, ok := e.classify()
	if !ok {
		return Model{}, false
	}
	m := Model{
		Provider: provider, ID: e.id, Kind: kind, Realtime: rt,
		MaxInput: toInt(e.MaxInputTokens), MaxOutput: toInt(e.MaxOutputTokens),
		Tools: e.SupportsFunctionCalling, Reasoning: e.SupportsReasoning, StructuredOutput: e.SupportsResponseSchema,
		Price: e.price(kind), Sources: []string{"litellm"},
	}
	m.Input, m.Output = e.modalities(kind)
	if d, err := time.Parse(time.DateOnly, e.DeprecationDate); err == nil && !d.After(now) {
		m.Status = "deprecated"
	}
	return m, true
}

func (e *llEntry) modalities(kind Kind) (in, out []string) {
	in, out = e.SupportedIn, e.SupportedOut
	if len(in) == 0 {
		switch kind {
		case KindASR, KindTranslate:
			in = []string{Audio}
		case KindTTS:
			in = []string{Text}
		case KindImage, KindVideo:
			in = []string{Text}
			if e.SupportsVision || e.Mode == "image_edit" {
				in = append(in, Image)
			}
		default:
			in = []string{Text}
			if e.SupportsVision {
				in = append(in, Image)
			}
			if e.SupportsAudioInput || kind == KindChat && e.Mode == "realtime" {
				in = append(in, Audio)
			}
			if e.SupportsPDFInput {
				in = append(in, PDF)
			}
		}
	}
	if len(out) == 0 {
		switch kind {
		case KindASR:
			out = []string{Text}
		case KindTTS:
			out = []string{Audio}
		case KindTranslate:
			out = []string{Text, Audio}
		case KindImage:
			out = []string{Image}
		case KindVideo:
			out = []string{Video}
		default:
			out = []string{Text}
			if e.SupportsAudioOutput || e.Mode == "realtime" {
				out = append(out, Audio)
			}
		}
	}
	return in, out
}
