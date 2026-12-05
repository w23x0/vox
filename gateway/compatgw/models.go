package compatgw

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
)

// GET /v1/models：OpenAI 的列表格式（object/data，每项 id/object/created/owned_by），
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
// 只列能做文本调用的 profile：声明了 Unary 或 ServerStream 的，以及没声明能力的（echo 这类，
// 按约定能用就列出来，让客户端自己试）。只支持 Duplex 的（实时语音翻译）列出来只会让人选错。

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

func (s *server) models(w http.ResponseWriter, r *http.Request) {
	t, err := s.resolve(r)
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	cat := catalog.Default()
	data := []wireModel{}
	for _, p := range t.Profiles() {
		if p.Spec != nil && !hasTextMode(p.Spec.Modes) {
			continue
		}
		m := wireModel{ID: p.Name, Object: "model", OwnedBy: "vox"}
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
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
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

func hasTextMode(modes []contract.Mode) bool {
	for _, m := range modes {
		if m == contract.Unary || m == contract.ServerStream {
			return true
		}
	}
	return false
}
