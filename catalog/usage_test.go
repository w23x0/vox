package catalog

import (
	"errors"
	"reflect"
	"testing"

	"github.com/w23x0/Vox/contract"
)

// 每个 Usage 字段都要落到一个计价项上，每个计价项都要有 Usage 字段喂得到——
// 漏一个，按那项收费的模型就会算不出钱（或者更糟，少算）。
func TestQuantityOfCoversEveryMeter(t *testing.T) {
	u := contract.Usage{
		InputTokens: 100, OutputTokens: 50,
		CacheReadTokens: 10, CacheWriteTokens: 5, InputAudioTokens: 20, InputImageTokens: 15,
		OutputAudioTokens: 30, ReasoningTokens: 8,
		InputAudioSeconds: 1.5, OutputAudioSeconds: 2.5, InputVideoSeconds: 3, OutputVideoSeconds: 4, SessionSeconds: 60,
		InputChars: 7, OutputChars: 9, Images: 2, Requests: 1,
	}
	want := Quantity{
		Input: 50, Output: 12, // 100−10−5−20−15，50−30−8
		CacheRead: 10, CacheWrite: 5, InputAudio: 20, InputImage: 15, OutputAudio: 30, Reasoning: 8,
		InputAudioSecond: 1.5, OutputAudioSecond: 2.5, InputVideoSecond: 3, OutputVideoSecond: 4, SessionSecond: 60,
		InputChar: 7, OutputChar: 9, PerImage: 2, PerRequest: 1,
	}
	got := QuantityOf(u)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("QuantityOf =\n%v\nwant\n%v", got, want)
	}
	// 结构体里每个字段都非零，所以上面的 want 必须用满全部计价项；这里再按反射数一遍，
	// 防止以后给 Usage 加了字段却忘了接到 QuantityOf。
	if n := reflect.TypeOf(u).NumField(); len(got) != n {
		t.Errorf("Usage has %d fields but QuantityOf produced %d meters", n, len(got))
	}
	all := []Meter{Input, Output, CacheRead, CacheWrite, Reasoning, InputAudio, OutputAudio, InputImage,
		InputAudioSecond, OutputAudioSecond, InputVideoSecond, OutputVideoSecond, SessionSecond,
		InputChar, OutputChar, PerImage, PerRequest}
	for _, m := range all {
		if _, ok := got[m]; !ok {
			t.Errorf("meter %s is not fed by any Usage field", m)
		}
	}
}

func TestQuantityOfOnlyDetails(t *testing.T) {
	// 只报了细分、总数为 0：剩余部分不能变成负数。
	q := QuantityOf(contract.Usage{InputAudioTokens: 20, OutputAudioTokens: 5})
	if !reflect.DeepEqual(q, Quantity{InputAudio: 20, OutputAudio: 5}) {
		t.Fatalf("q = %v", q)
	}
	if len(QuantityOf(contract.Usage{})) != 0 {
		t.Fatal("zero usage should produce no meters")
	}
}

func TestCostUsageMeters(t *testing.T) {
	p := &Price{Currency: "USD", Rates: map[Meter]float64{Input: 1, Output: 2, CacheRead: 0.1}}

	// 缓存命中拆出来按缓存价：(90×1 + 10×0.1 + 5×2) / 1e6
	got, err := p.CostUsage(contract.Usage{InputTokens: 100, CacheReadTokens: 10, OutputTokens: 5})
	if err != nil || !near(got, (90+1+10)/1e6) {
		t.Errorf("cached = %v (%v)", got, err)
	}
	// 没单列思考价：思考 token 按输出计。
	got, err = p.CostUsage(contract.Usage{OutputTokens: 10, ReasoningTokens: 4})
	if err != nil || !near(got, 10*2/1e6) {
		t.Errorf("reasoning folded = %v (%v)", got, err)
	}
	// 单列了思考价：分开算。
	pr := &Price{Currency: "USD", Rates: map[Meter]float64{Output: 2, Reasoning: 5}}
	got, err = pr.CostUsage(contract.Usage{OutputTokens: 10, ReasoningTokens: 4})
	if err != nil || !near(got, (6*2+4*5)/1e6) {
		t.Errorf("reasoning split = %v (%v)", got, err)
	}
	// 其余细分没单价：报 ErrNotPriced，不按普通输入价、也不按 0 计。
	if _, err := p.CostUsage(contract.Usage{InputTokens: 10, InputAudioTokens: 10}); !errors.Is(err, ErrNotPriced) {
		t.Errorf("unpriced audio tokens: err = %v", err)
	}
	if _, err := p.CostUsage(contract.Usage{InputAudioSeconds: 1}); !errors.Is(err, ErrNotPriced) {
		t.Errorf("unpriced seconds: err = %v", err)
	}
	// 只有 token 的老用法结果不变。
	got, err = p.CostUsage(contract.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000})
	if err != nil || !near(got, 3) {
		t.Errorf("tokens only = %v (%v)", got, err)
	}
}

// 实时翻译：用百炼文档「服务端事件」里 response.done 的样例用量（输入 text 20 + audio 27，输出 text 2 + audio 7）
// 按快照里的北京价算。固定系统提示的输入 text_tokens 文档写明不计费，补充表记为 Input 0。
func TestCostUsageLiveTranslate(t *testing.T) {
	m, ok := Default().Lookup("alibaba-cn", "qwen3.8-livetranslate-flash-realtime")
	if !ok || m.Price == nil {
		t.Fatal("livetranslate missing from catalog")
	}
	u := contract.Usage{InputTokens: 47, InputAudioTokens: 27, OutputTokens: 9, OutputAudioTokens: 7}
	got, err := m.Price.CostUsage(u)
	want := (20*0 + 27*40.0 + 2*100.0 + 7*160.0) / 1e6
	if err != nil || !near(got, want) || m.Price.Currency != "CNY" {
		t.Fatalf("cost = %v %s (%v), want %v CNY", got, m.Price.Currency, err, want)
	}
}

// 补充表改了数字但快照没跟着改（快照要联网重新生成，有时只手工改几行），这里会抓到。
func TestSnapshotMatchesSupplementPrices(t *testing.T) {
	c := Default()
	for _, s := range supplement {
		got, ok := c.Lookup(s.Provider, s.ID)
		if !ok || got.Price == nil || s.Price == nil {
			continue // 是否收录由 TestSupplement 管
		}
		if got.Price.Currency != s.Price.Currency || !reflect.DeepEqual(got.Price.Rates, s.Price.Rates) {
			t.Errorf("%s: snapshot rates %v %v, supplement %v %v", s.Key(),
				got.Price.Currency, got.Price.Rates, s.Price.Currency, s.Price.Rates)
		}
	}
}
