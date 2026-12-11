package compatgw

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
)

// GET /v1/models、GET /v1/models/{id}：OpenAI 和 Anthropic 共用这两个路径，按请求头分：
// 带 anthropic-version（Anthropic SDK 每个请求都带，OpenAI 客户端从不带）就回 Anthropic 格式，否则 OpenAI 格式。
// 两种格式列的是同一批 profile，按名字排序。
//
// OpenAI 格式（列表 object/data，每项 id/object/created/owned_by）（object/data，每项 id/object/created/owned_by），
// id 是 Vox profile 名。profile 声明了 Spec.Upstream、且模型目录里查得到时，再附上：
//
//	upstream            背后的厂商模型（"provider/id"）
//	name                展示名
//	context_length      上下文窗口（token）
//	max_input_tokens    单次最大输入（目录里有单独声明时）
//	max_output_tokens   单次最大输出
//	input_modalities    上游模型接受的输入模态（注意：兼容接口目前只传文本）
//	output_modalities
//	status              deprecated / beta……（正常在售时省略）
//	pricing             标准价：币种 + 各计价项单价及单位 + 长上下文分档
//
// created 用目录里的发布日期，查不到为 0。OpenAI 客户端只读基本四项，多出的字段会被忽略。
// OpenAI 格式列出全部 profile：Vox 是通用的模型调用底座，插件和外部工具靠这个列表按「能做什么」挑模型
// （OpenAI 自己的 /v1/models 也列识别、实时等全部模型）。声明了能力的 profile 另带：
//
//	description         这个模型能做什么的中文说明（Spec.Description，driver 从已知模型表取；手填的模型名没有）
//	modes               能用的调用方式（unary / stream / duplex）
//	input_kinds         收哪几类帧（text / audio / image，Spec.Input）
//	output_kinds        出哪几类帧（Spec.Output）：出 image 的经 /v1/images/generations 调，
//	                    出 audio 又能 unary / stream 的（合成语音）经 /v1/audio/speech 调
//	live_translate      实时翻译能力（contract.LiveTranslate 原样），经 /v1/realtime/translations 或 /v1/realtime 用
//	transcribe          语音识别能力（contract.Transcribe 原样），经 /v1/realtime?intent=transcription 用
//	                    （unary = 手动提交一段识别一段，duplex = 服务端断句边说边出），unary 的也能经 /v1/audio/transcriptions 调
//
// Anthropic 格式只列能经 /v1/messages 做文本对话的：声明了 Unary 或 ServerStream、收发文字（声明了 Input / Output 时）、
// 又不是语音模型（识别 / 翻译）的，
// 以及没声明能力的（echo 这类，按约定能用就列出来，让客户端自己试）。

type wireModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`

	Upstream         string       `json:"upstream,omitempty"`
	Name             string       `json:"name,omitempty"`
	ContextLength    int64        `json:"context_length,omitempty"`
	MaxInputTokens   int64        `json:"max_input_tokens,omitempty"`
	MaxOutputTokens  int64        `json:"max_output_tokens,omitempty"`
	InputModalities  []string     `json:"input_modalities,omitempty"`
	OutputModalities []string     `json:"output_modalities,omitempty"`
	Status           string       `json:"status,omitempty"`
	Pricing          *wirePricing `json:"pricing,omitempty"`

	Description   string                  `json:"description,omitempty"`
	Modes         []contract.Mode         `json:"modes,omitempty"`
	InputKinds    []contract.Kind         `json:"input_kinds,omitempty"`
	OutputKinds   []contract.Kind         `json:"output_kinds,omitempty"`
	LiveTranslate *contract.LiveTranslate `json:"live_translate,omitempty"`
	Transcribe    *contract.Transcribe    `json:"transcribe,omitempty"`
}

type wirePricing struct {
	Currency   string              `json:"currency"`
	Rates      map[string]wireRate `json:"rates"`
	Tiers      []wireTier          `json:"tiers,omitempty"`
	Unverified bool                `json:"unverified,omitempty"` // 没在官方页面核实过，可能不全
}

// wireRate 是一个计价项的单价：每 Per 用量 Price（币种见 wirePricing.Currency）。
type wireRate struct {
	Price float64 `json:"price"`
	Per   string  `json:"per"` // "1M tokens" | "1M chars" | "second" | "image" | "request"
}

// wireTier：单次请求输入超过 AboveInputTokens 时整次按本档计价，本档没列的计价项沿用基础价。
type wireTier struct {
	AboveInputTokens int64               `json:"above_input_tokens"`
	Rates            map[string]wireRate `json:"rates"`
}

// isAnthropic：Anthropic SDK 每个请求都带 anthropic-version，OpenAI 客户端不带。
func isAnthropic(r *http.Request) bool { return r.Header.Get("anthropic-version") != "" }

// listModels 返回 profile（按名字排序），带目录信息的填上。chatOnly = 只要能经 /v1/messages 做文本对话的（Anthropic 格式）。
func (s *server) listModels(r *http.Request, chatOnly bool) ([]wireModel, error) {
	t, err := s.resolve(r)
	if err != nil {
		return nil, err
	}
	cat := catalog.Default()
	data := []wireModel{}
	for _, p := range t.Profiles() {
		if chatOnly && p.Spec != nil && !isChatModel(p.Spec) {
			continue
		}
		m := wireModel{ID: p.Name, Object: "model", OwnedBy: "vox"}
		if p.Spec != nil {
			m.Description, m.Modes, m.LiveTranslate, m.Transcribe = p.Spec.Description, p.Spec.Modes, p.Spec.LiveTranslate, p.Spec.Transcribe
			m.InputKinds, m.OutputKinds = p.Spec.Input, p.Spec.Output
		}
		if p.Spec != nil && p.Spec.Upstream != "" {
			m.Upstream = p.Spec.Upstream
			if prov, id, ok := strings.Cut(p.Spec.Upstream, "/"); ok {
				if cm, ok := cat.Lookup(prov, id); ok {
					fillFromCatalog(&m, cm)
				}
			}
		}
		data = append(data, m)
	}
	return data, nil
}

func (s *server) models(w http.ResponseWriter, r *http.Request) {
	if isAnthropic(r) {
		s.anthropicModels(w, r)
		return
	}
	data, err := s.listModels(r, false)
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// model 是 GET /v1/models/{id}：只认列表里有的 profile，没有回 404。
func (s *server) model(w http.ResponseWriter, r *http.Request) {
	anth := isAnthropic(r)
	if anth {
		if err := checkWorkspace(r); err != nil {
			writeAnthropicError(w, http.StatusBadRequest, "", err.Error())
			return
		}
	}
	data, err := s.listModels(r, anth)
	if err != nil {
		if anth {
			failEngine(messagesDialect, w, err)
		} else {
			failEngine(chatDialect, w, err)
		}
		return
	}
	id := r.PathValue("id")
	i := slices.IndexFunc(data, func(m wireModel) bool { return m.ID == id })
	switch {
	case i < 0 && anth:
		writeAnthropicError(w, http.StatusNotFound, "", fmt.Sprintf("model: %s", id))
	case i < 0:
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("The model %q does not exist", id))
	case anth:
		writeJSON(w, http.StatusOK, anthropicModel(data[i]))
	default:
		writeJSON(w, http.StatusOK, data[i])
	}
}

// ---------- Anthropic 格式 ----------
//
// 对照 anthropic-python 2.17 的 types/model_info.py、resources/models.py、pagination.py（SyncPage）。
// 每项必填 type/id/display_name/created_at/lifecycle；能从目录查到的再给 max_input_tokens（上下文窗口，
// 目录单独声明了单次最大输入时用它）和 max_tokens（单次最大输出）。capabilities 是 Anthropic 自家功能
// （batch、citations、thinking……）的清单，Vox 都没有，不给；deprecated_at / retires_at / line 不知道，给 null。
// Vox 多给的 upstream、pricing 等只在 OpenAI 格式里有。
//
// display_name 是目录里的展示名，查不到就用 profile 名；created_at 是发布日期，查不到给 Unix 纪元（SDK 文档说未知时就是这样）。
// lifecycle：目录标了 deprecated 的是 deprecated，其余（含 beta）是 active。Vox 不列已下线的模型，所以没有 retired。
//
// 分页：after_id / before_id（不能同时给）/ limit（1–1000，默认 20），回 has_more / first_id / last_id。
// before_id 给的是紧挨着它前面的那一页，has_more 说的是那一页再往前还有没有。游标指向不存在的 profile 回 400。
// 过滤：lifecycle[]（SDK 的数组写法），不给时列 active + deprecated，和 Anthropic 一样。
// 请求头 anthropic-workspace-id 回 400：Vox 没有工作区，选租户用 X-Vox-Tenant。anthropic-beta 头和 ?beta=true
// （SDK 的 beta.models 会带）不影响结果，放行。

type anthropicModelInfo struct {
	Type           string  `json:"type"`
	ID             string  `json:"id"`
	DisplayName    string  `json:"display_name"`
	CreatedAt      string  `json:"created_at"`
	Lifecycle      string  `json:"lifecycle"`
	MaxInputTokens int64   `json:"max_input_tokens,omitempty"`
	MaxTokens      int64   `json:"max_tokens,omitempty"`
	DeprecatedAt   *string `json:"deprecated_at"`
	RetiresAt      *string `json:"retires_at"`
	Line           *string `json:"line"`
}

func anthropicModel(m wireModel) anthropicModelInfo {
	a := anthropicModelInfo{Type: "model", ID: m.ID, DisplayName: m.Name, Lifecycle: anthropicLifecycle(m),
		CreatedAt: time.Unix(m.Created, 0).UTC().Format(time.RFC3339), MaxInputTokens: m.MaxInputTokens, MaxTokens: m.MaxOutputTokens}
	if a.DisplayName == "" {
		a.DisplayName = m.ID
	}
	if a.MaxInputTokens == 0 {
		a.MaxInputTokens = m.ContextLength
	}
	return a
}

func anthropicLifecycle(m wireModel) string {
	if m.Status == "deprecated" {
		return "deprecated"
	}
	return "active"
}

func checkWorkspace(r *http.Request) error {
	if r.Header.Get("anthropic-workspace-id") != "" {
		return errors.New("anthropic-workspace-id: Vox has no workspaces; select a tenant with the X-Vox-Tenant header")
	}
	return nil
}

// anthropicListQuery 是解析后的列表参数。
type anthropicListQuery struct {
	after, before string
	limit         int
	lifecycle     []string
}

func parseAnthropicListQuery(r *http.Request) (anthropicListQuery, error) {
	q := anthropicListQuery{limit: 20}
	for k, vs := range r.URL.Query() {
		v := vs[len(vs)-1]
		switch k {
		case "after_id":
			q.after = v
		case "before_id":
			q.before = v
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1000 {
				return q, fmt.Errorf("limit: must be an integer between 1 and 1000, got %q", v)
			}
			q.limit = n
		case "lifecycle[]", "lifecycle":
			for _, v := range vs {
				for _, l := range strings.Split(v, ",") {
					if l != "active" && l != "deprecated" && l != "retired" {
						return q, fmt.Errorf("lifecycle: unknown stage %q (want active, deprecated or retired)", l)
					}
					if !slices.Contains(q.lifecycle, l) {
						q.lifecycle = append(q.lifecycle, l)
					}
				}
			}
		case "beta":
		default:
			return q, fmt.Errorf("%s: unsupported query parameter", k)
		}
	}
	if q.after != "" && q.before != "" {
		return q, errors.New("after_id and before_id cannot be used together")
	}
	if q.lifecycle == nil {
		q.lifecycle = []string{"active", "deprecated"}
	}
	return q, nil
}

func (s *server) anthropicModels(w http.ResponseWriter, r *http.Request) {
	q, err := parseAnthropicListQuery(r)
	if err == nil {
		err = checkWorkspace(r)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "", err.Error())
		return
	}
	all, err := s.listModels(r, true)
	if err != nil {
		failEngine(messagesDialect, w, err)
		return
	}
	items := []anthropicModelInfo{}
	for _, m := range all {
		if a := anthropicModel(m); slices.Contains(q.lifecycle, a.Lifecycle) {
			items = append(items, a)
		}
	}
	index := func(id string) int {
		return slices.IndexFunc(items, func(a anthropicModelInfo) bool { return a.ID == id })
	}
	lo, hi := 0, len(items)
	var more bool
	switch {
	case q.before != "":
		i := index(q.before)
		if i < 0 {
			writeAnthropicError(w, http.StatusBadRequest, "", fmt.Sprintf("before_id: no model %q in this list", q.before))
			return
		}
		lo, hi = max(0, i-q.limit), i
		more = lo > 0
	default:
		if q.after != "" {
			i := index(q.after)
			if i < 0 {
				writeAnthropicError(w, http.StatusBadRequest, "", fmt.Sprintf("after_id: no model %q in this list", q.after))
				return
			}
			lo = i + 1
		}
		hi = min(len(items), lo+q.limit)
		more = hi < len(items)
	}
	page := items[lo:hi]
	var first, last *string
	if len(page) > 0 {
		first, last = &page[0].ID, &page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": page, "has_more": more, "first_id": first, "last_id": last})
}

// fillFromCatalog 只认精确的 provider/id：同名模型在别家（或另一个地域）的价格和币种都不一样，借来就是错的。
func fillFromCatalog(w *wireModel, m catalog.Model) {
	w.Name = m.Name
	w.ContextLength = m.Context
	w.MaxInputTokens = m.MaxInput
	w.MaxOutputTokens = m.MaxOutput
	w.InputModalities = m.Input
	w.OutputModalities = m.Output
	w.Status = m.Status
	if t, err := time.Parse(time.DateOnly, m.Released); err == nil {
		w.Created = t.Unix()
	}
	if p := m.Price; p != nil && len(p.Rates) > 0 {
		wp := &wirePricing{Currency: p.Currency, Rates: wireRates(p.Rates), Unverified: p.Unverified}
		tiers := append([]catalog.Tier(nil), p.Tiers...)
		sort.Slice(tiers, func(i, j int) bool { return tiers[i].Above < tiers[j].Above })
		for _, t := range tiers {
			wp.Tiers = append(wp.Tiers, wireTier{AboveInputTokens: t.Above, Rates: wireRates(t.Rates)})
		}
		w.Pricing = wp
	}
}

func wireRates(rates map[catalog.Meter]float64) map[string]wireRate {
	out := make(map[string]wireRate, len(rates))
	for m, v := range rates {
		out[string(m)] = wireRate{Price: v, Per: m.Unit()}
	}
	return out
}

// isChatModel：能做文本对话（Unary / ServerStream），且不是收语音的识别、翻译模型（它们的 Unary 收的是音频），
// 也不是声明了只出音频 / 图片（合成语音、生图）或不收文字的模型。
func isChatModel(sp *contract.Spec) bool {
	textIO := (len(sp.Input) == 0 || slices.Contains(sp.Input, contract.KindText)) &&
		(len(sp.Output) == 0 || slices.Contains(sp.Output, contract.KindText))
	return hasTextMode(sp.Modes) && textIO && sp.Transcribe == nil && sp.LiveTranslate == nil
}

func hasTextMode(modes []contract.Mode) bool {
	for _, m := range modes {
		if m == contract.Unary || m == contract.ServerStream {
			return true
		}
	}
	return false
}
