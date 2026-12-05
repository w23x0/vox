package catalog

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

// 这些测试都跑在 go:embed 进来的真实快照上（由 go generate 从 models.dev + LiteLLM 线上数据生成）。
// 快照重新生成后，上游数字可能变动，所以断言尽量写「结构/口径」而非具体单价；补充表的数字是我们自己维护的，可以写死。

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9*math.Max(1, math.Abs(b)) }

func TestSnapshotSize(t *testing.T) {
	if n := len(snapshot); n > 512<<10 {
		t.Fatalf("snapshot is %d bytes; keep it under 512 KiB (trim providers or fields)", n)
	}
	c := Default()
	if len(c.Providers) < 10 || len(c.Models) < 300 {
		t.Fatalf("snapshot looks truncated: %d providers, %d models", len(c.Providers), len(c.Models))
	}
	if c.Generated == "" || len(c.Sources) != 3 {
		t.Fatalf("missing metadata: generated=%q sources=%v", c.Generated, c.Sources)
	}
}

func TestGPTSeries(t *testing.T) {
	c := Default()
	m, ok := c.Lookup("openai", "gpt-4o")
	if !ok {
		t.Fatal("openai/gpt-4o not found")
	}
	if m.Context != 128000 {
		t.Errorf("gpt-4o context = %d, want 128000", m.Context)
	}
	if m.Kind != KindChat || !m.Can(Image) || !m.Emits(Text) || !m.Tools {
		t.Errorf("gpt-4o capabilities wrong: %+v", m)
	}
	if m.Price == nil || m.Price.Currency != "USD" || m.Price.Rates[Input] <= 0 || m.Price.Rates[Output] <= m.Price.Rates[Input] {
		t.Fatalf("gpt-4o price wrong: %+v", m.Price)
	}

	// 计费钩子：contract.Usage → 美元。
	got, err := m.Price.CostUsage(contract.Usage{InputTokens: 1_000_000, OutputTokens: 500_000})
	if err != nil {
		t.Fatal(err)
	}
	want := m.Price.Rates[Input] + m.Price.Rates[Output]/2
	if !near(got, want) {
		t.Errorf("cost = %v, want %v", got, want)
	}

	// 裸模型名：OpenAI 自家排在最前。
	found := c.Find("gpt-4o")
	if len(found) == 0 || found[0].Provider != "openai" {
		t.Errorf("Find(gpt-4o) = %v", found)
	}
	if f := c.Find("openai/gpt-4o"); len(f) != 1 || f[0].ID != "gpt-4o" {
		t.Errorf("Find(openai/gpt-4o) = %v", f)
	}

	// LiteLLM 补来的实时模型：音频 token 计价。
	rt, ok := c.Lookup("openai", "gpt-realtime")
	if !ok || !rt.Realtime || !rt.Emits(Audio) || rt.Price == nil || rt.Price.Rates[InputAudio] <= 0 {
		t.Errorf("openai/gpt-realtime = %+v (price %+v)", rt, rt.Price)
	}
	// 按字符计价的 TTS。
	tts, ok := c.Lookup("openai", "tts-1")
	if !ok || tts.Kind != KindTTS || tts.Price == nil || tts.Price.Rates[InputChar] <= 0 {
		t.Errorf("openai/tts-1 = %+v", tts)
	}
}

func TestQwenSeries(t *testing.T) {
	c := Default()
	for _, p := range []string{"alibaba", "alibaba-cn"} {
		m, ok := c.Lookup(p, "qwen-plus")
		if !ok {
			t.Fatalf("%s/qwen-plus not found", p)
		}
		if m.Context < 128000 {
			t.Errorf("%s/qwen-plus context = %d", p, m.Context)
		}
		if m.Price == nil || m.Price.Rates[Input] <= 0 || m.Price.Rates[Output] <= 0 {
			t.Errorf("%s/qwen-plus price = %+v", p, m.Price)
		}
	}

	// 长上下文分档：qwen-flash 超过 256k 输入后整次按高档计价。
	m, ok := c.Lookup("alibaba", "qwen-flash")
	if !ok || m.Price == nil || len(m.Price.Tiers) == 0 {
		t.Fatalf("alibaba/qwen-flash should have tiered pricing: %+v", m.Price)
	}
	tier := m.Price.Tiers[len(m.Price.Tiers)-1]
	small, err := m.Price.Cost(Quantity{Input: 1000, Output: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if want := (m.Price.Rates[Input] + m.Price.Rates[Output]) * 1000 / 1e6; !near(small, want) {
		t.Errorf("small request cost %v, want %v", small, want)
	}
	big := float64(tier.Above + 1)
	gotBig, err := m.Price.Cost(Quantity{Input: big})
	if err != nil {
		t.Fatal(err)
	}
	if want := tier.Rates[Input] * big / 1e6; !near(gotBig, want) {
		t.Errorf("long-context cost %v, want %v (tier above %d)", gotBig, want, tier.Above)
	}
}

func TestAlibabaSupplement(t *testing.T) {
	c := Default()

	// 实时翻译：北京人民币、新加坡美元，按音频 token 计价。
	cn, ok := c.Lookup("alibaba-cn", "qwen3.8-livetranslate-flash-realtime")
	if !ok {
		t.Fatal("alibaba-cn/qwen3.8-livetranslate-flash-realtime missing")
	}
	if cn.Kind != KindTranslate || !cn.Realtime || cn.Context != 53248 || cn.MaxOutput != 4096 {
		t.Errorf("livetranslate metadata wrong: %+v", cn)
	}
	if p := cn.Price; p.Currency != "CNY" || p.Rates[InputAudio] != 40 || p.Rates[OutputAudio] != 160 || p.Ref == "" || p.Checked == "" {
		t.Errorf("livetranslate CN price wrong: %+v", p)
	}
	intl, ok := c.Lookup("alibaba", "qwen3.8-livetranslate-flash-realtime")
	if !ok || intl.Price.Currency != "USD" || intl.Price.Rates[InputAudio] != 7.5 {
		t.Errorf("livetranslate intl price wrong: %+v", intl.Price)
	}
	// 一分钟同传：输入 60 s × 7 token/s，输出 60 s × 12.5 token/s。
	cost, err := cn.Price.Cost(Quantity{InputAudio: 420, OutputAudio: 750})
	if err != nil {
		t.Fatal(err)
	}
	if want := (420*40 + 750*160) / 1e6; !near(cost, want) {
		t.Errorf("one minute of livetranslate = %v CNY, want %v", cost, want)
	}

	// 实时 ASR：按秒。
	asr, ok := c.Lookup("alibaba-cn", "qwen3-asr-flash-realtime")
	if !ok || asr.Kind != KindASR || !asr.Realtime {
		t.Fatalf("qwen3-asr-flash-realtime = %+v", asr)
	}
	if cost, err := asr.Price.Cost(Quantity{InputAudioSecond: 3600}); err != nil || !near(cost, 3600*0.00033) {
		t.Errorf("one hour of realtime ASR = %v (%v)", cost, err)
	}
	// 按 token 记账会被拒绝，而不是悄悄记 0。
	if _, err := asr.Price.CostUsage(contract.Usage{InputTokens: 100}); !errors.Is(err, ErrNotPriced) {
		t.Errorf("token usage on a per-second model: err = %v, want ErrNotPriced", err)
	}

	// 实时 TTS：按字符，每万字符 1 元 = 每百万字符 100 元。
	tts, ok := c.Lookup("alibaba-cn", "cosyvoice-v3-flash")
	if !ok || tts.Price.Rates[InputChar] != 100 {
		t.Errorf("cosyvoice-v3-flash = %+v", tts.Price)
	}
	if cost, _ := tts.Price.Cost(Quantity{InputChar: 10_000}); !near(cost, 1) {
		t.Errorf("10k chars of TTS = %v CNY, want 1", cost)
	}

	// 已下线的模型：标了未核实，没有单价的不进 Priced 结果。
	gone, ok := c.Lookup("alibaba-cn", "qwen-tts-realtime")
	if !ok || gone.Status != "deprecated" || !gone.Price.Unverified {
		t.Errorf("qwen-tts-realtime = %+v", gone)
	}
	for _, m := range c.Select(Filter{Provider: "alibaba-cn", Priced: true}) {
		if m.ID == "qwen-tts-realtime" {
			t.Error("unpriced placeholder leaked into Priced selection")
		}
	}

	// 补充表的每条价格都要有出处。
	for _, m := range supplement {
		if m.Price == nil || m.Price.Source != "vox" || m.Price.Ref == "" || m.Price.Checked == "" {
			t.Errorf("%s: supplement price lacks source: %+v", m.Key(), m.Price)
		}
		if !m.Price.Unverified && len(m.Price.Rates) == 0 {
			t.Errorf("%s: verified price with no rates", m.Key())
		}
		if got, ok := c.Lookup(m.Provider, m.ID); !ok || got.Price != nil && got.Price.Source != "vox" {
			t.Errorf("%s: supplement did not win the merge", m.Key())
		}
	}
}

func TestSelect(t *testing.T) {
	c := Default()
	yes := true
	rt := c.Select(Filter{Kind: KindASR, Realtime: &yes, Priced: true})
	providers := map[string]bool{}
	for _, m := range rt {
		if m.Kind != KindASR || !m.Realtime || m.Price == nil {
			t.Fatalf("filter leaked %+v", m)
		}
		providers[m.Provider] = true
	}
	if !providers["alibaba-cn"] || len(providers) < 3 {
		t.Errorf("realtime ASR providers = %v", providers)
	}

	imgs := c.Select(Filter{Provider: "openai", Output: Image})
	if len(imgs) == 0 {
		t.Error("no openai image models")
	}
	for _, m := range imgs {
		if !m.Emits(Image) {
			t.Errorf("%s does not emit images", m.Key())
		}
	}
	for _, m := range c.Select(Filter{Current: true}) {
		if m.Status == "deprecated" {
			t.Fatalf("Current filter leaked %s", m.Key())
		}
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	c := Default()
	var buf bytes.Buffer
	if err := c.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), snapshot) {
		t.Error("Encode(Default()) differs from the embedded snapshot; snapshot.json was edited by hand or the encoder changed — rerun go generate")
	}
	d, err := Load(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Models, c.Models) || !reflect.DeepEqual(d.Providers, c.Providers) {
		t.Error("round trip changed the catalog")
	}
}

func TestUnknown(t *testing.T) {
	c := Default()
	if _, ok := c.Lookup("openai", "no-such-model"); ok {
		t.Error("found a model that does not exist")
	}
	if f := c.Find("no-such-model"); len(f) != 0 {
		t.Errorf("Find returned %v", f)
	}
	if _, ok := c.Provider("alibaba-cn"); !ok {
		t.Error("provider alibaba-cn missing")
	}
}

// TestBuildOnline 真的从 models.dev 和 LiteLLM 拉一次再合并。默认跳过（CI 不依赖外网），
// 设置 VOX_CATALOG_ONLINE=1 运行。
func TestBuildOnline(t *testing.T) {
	if os.Getenv("VOX_CATALOG_ONLINE") == "" {
		t.Skip("set VOX_CATALOG_ONLINE=1 to fetch live sources")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, st, err := Build(ctx, Options{Client: &http.Client{Timeout: 90 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if st.ModelsDev < 200 || st.LiteLLMMatched < 50 || st.SupplementAdded+st.SupplementMerged != len(supplement) {
		t.Errorf("suspicious stats: %+v", st)
	}
	if _, ok := c.Lookup("openai", "gpt-4o"); !ok {
		t.Error("live build lacks openai/gpt-4o")
	}
	var buf bytes.Buffer
	if err := c.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() > 512<<10 {
		t.Errorf("live snapshot would be %d bytes", buf.Len())
	}
}
