package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"

	_ "github.com/w23x0/Vox/drivers/echo"
)

// 计费钩子的测试用一份自己写的小目录，单价写死，结果不随快照变化。
const testCatalog = `{"generated":"test","sources":[],"providers":[{"id":"p","name":"P"}],"models":[
 {"provider":"p","id":"tok","kind":"chat","price":{"currency":"USD","rates":{"input":1,"output":2},"source":"test"}},
 {"provider":"p","id":"sec","kind":"asr","price":{"currency":"CNY","rates":{"input_audio_second":0.5},"source":"test"}},
 {"provider":"p","id":"free","kind":"chat","sources":["test"]}
]}`

func testCat(t *testing.T) *catalog.Catalog {
	c, err := catalog.Load(strings.NewReader(testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// recorder 记下每次 SessionEnd。
type recorder struct {
	NopHooks
	mu     sync.Mutex
	ends   []Stats
	errs   []error
	infos  []SessionInfo
	deltas []contract.Usage
}

func (r *recorder) Usage(_ SessionInfo, u contract.Usage) {
	r.mu.Lock()
	r.deltas = append(r.deltas, u)
	r.mu.Unlock()
}

func (r *recorder) SessionEnd(s SessionInfo, st Stats, err error) {
	r.mu.Lock()
	r.infos, r.ends, r.errs = append(r.infos, s), append(r.ends, st), append(r.errs, err)
	r.mu.Unlock()
}

func (r *recorder) only(t *testing.T) (SessionInfo, Stats, error) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.ends) != 1 {
		t.Fatalf("SessionEnd called %d times, want 1", len(r.ends))
	}
	return r.infos[0], r.ends[0], r.errs[0]
}

// scripted 是测试专用 driver：先上报两次增量用量，再按配置正常返回、报错、或挂起直到被取消。
// 它只用来驱动内核的收尾路径，不模拟任何厂商。
type scripted struct{}

type scriptCfg struct {
	Upstream string `json:"upstream"`
	Then     string `json:"then"` // "ok" | "fail" | "hang"
}

type scriptedModel struct{ cfg scriptCfg }

func (scripted) Open(raw json.RawMessage) (contract.Model, error) {
	var c scriptCfg
	err := json.Unmarshal(raw, &c)
	return scriptedModel{c}, err
}

func (m scriptedModel) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.Duplex}, Upstream: m.cfg.Upstream}
}

func (m scriptedModel) Run(ctx context.Context, c contract.Call) error {
	c.Report(contract.Usage{InputTokens: 300_000, InputAudioSeconds: 4})
	c.Report(contract.Usage{OutputTokens: 100_000, InputAudioSeconds: 6})
	if err := c.Out.Put(ctx, contract.Text("x")); err != nil {
		return err
	}
	switch m.cfg.Then {
	case "fail":
		return errors.New("upstream exploded")
	case "hang":
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func init() { contract.Register("engine-test-scripted", scripted{}) }

func openTenant(t *testing.T, h Hooks, profiles map[string]Profile) *Tenant {
	t.Helper()
	e := New(h, WithCatalog(testCat(t)))
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

func script(upstream, then string) Profile {
	b, _ := json.Marshal(scriptCfg{Upstream: upstream, Then: then})
	return Profile{Driver: "engine-test-scripted", Config: b}
}

func runToEnd(t *testing.T, ten *Tenant, profile string, cancelAfterFirst bool) *Session {
	t.Helper()
	s, err := ten.Open(context.Background(), OpenOptions{Profile: profile, Mode: contract.Duplex})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 16)
	s.Start()
	if cancelAfterFirst {
		<-sub.C() // 等模型真的跑起来、用量已上报
		s.Cancel()
	}
	s.CloseInput()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session did not finish")
	}
	return s
}

func TestBillingOK(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{"m": script("p/tok", "ok")})
	s := runToEnd(t, ten, "m", false)

	info, st, err := rec.only(t)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if info.Profile != "m" || info.Driver != "engine-test-scripted" || info.Upstream != "p/tok" {
		t.Errorf("info = %+v", info)
	}
	want := contract.Usage{InputTokens: 300_000, OutputTokens: 100_000, InputAudioSeconds: 10}
	if !st.UsageReported || st.Usage != want {
		t.Errorf("usage = %+v (reported %v), want %+v", st.Usage, st.UsageReported, want)
	}
	if len(rec.deltas) != 2 {
		t.Errorf("Usage hook called %d times, want 2 (one per Report)", len(rec.deltas))
	}
	if u, ok := s.Usage(); !ok || u != want {
		t.Errorf("Session.Usage = %+v %v", u, ok)
	}
	// 这个模型只按 token 定价，而用量里还有输入音频秒数 → 算不出，不记 0。
	if !errors.Is(st.Cost.Err, catalog.ErrNotPriced) || st.Cost.Amount != 0 {
		t.Errorf("cost = %+v, want ErrNotPriced", st.Cost)
	}
	if st.Cost.Currency != "USD" || st.Cost.Price == nil {
		t.Errorf("price info should still be attached: %+v", st.Cost)
	}
}

func TestBillingPriced(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{"asr": script("p/sec", "ok")})
	// 按秒计价的模型收到了 token 用量 → 算不出。
	runToEnd(t, ten, "asr", false)
	if _, st, _ := rec.only(t); !errors.Is(st.Cost.Err, catalog.ErrNotPriced) {
		t.Errorf("token usage on per-second model: %+v", st.Cost)
	}

	// 只报秒数（echo 配置里写死的数）→ 12 秒 × 0.5 元。
	rec = &recorder{}
	ten = openTenant(t, rec, map[string]Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(`{"upstream":"p/sec","usage":{"input_audio_seconds":12}}`)},
	})
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "echo", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	_ = s.Send(context.Background(), contract.Text("hi"))
	s.CloseInput()
	<-s.Done()
	_, st, err := rec.only(t)
	if err != nil || st.Cost.Err != nil || st.Cost.Amount != 6 || st.Cost.Currency != "CNY" {
		t.Fatalf("echo per-second cost = %+v err %v, want 6 CNY", st.Cost, err)
	}
}

func TestBillingError(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{"m": script("p/tok", "fail")})
	runToEnd(t, ten, "m", false)
	_, st, err := rec.only(t)
	if err == nil || !strings.Contains(err.Error(), "exploded") {
		t.Fatalf("err = %v", err)
	}
	// 出错前上报的用量照样记账。
	if !st.UsageReported || st.Usage.InputTokens != 300_000 || st.Usage.OutputTokens != 100_000 {
		t.Errorf("usage on error = %+v", st.Usage)
	}
}

func TestBillingCancelMidCall(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{"m": script("p/tok", "hang")})
	runToEnd(t, ten, "m", true)
	_, st, err := rec.only(t)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !st.UsageReported || st.Usage.InputTokens != 300_000 {
		t.Errorf("usage on cancel = %+v", st.Usage)
	}
}

func TestBillingCancelBeforeStart(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{"m": script("p/tok", "ok")})
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "m", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	s.Cancel()
	<-s.Done()
	_, st, err := rec.only(t)
	if !errors.Is(err, context.Canceled) || st.UsageReported {
		t.Fatalf("err %v reported %v", err, st.UsageReported)
	}
	// 价格找得到，但 driver 没报用量：报 ErrNoUsage，不当成「花了 0 元」。
	if !errors.Is(st.Cost.Err, ErrNoUsage) || st.Cost.Currency != "USD" {
		t.Errorf("cost = %+v, want ErrNoUsage with price attached", st.Cost)
	}
}

func TestBillingTokenCost(t *testing.T) {
	rec := &recorder{}
	ten := openTenant(t, rec, map[string]Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(`{"upstream":"p/tok","usage":{"input_tokens":2000000,"output_tokens":500000}}`)},
	})
	s, _ := ten.Open(context.Background(), OpenOptions{Profile: "echo", Mode: contract.Unary})
	s.Start()
	s.CloseInput()
	<-s.Done()
	_, st, _ := rec.only(t)
	if st.Cost.Err != nil || st.Cost.Amount != 3 || st.Cost.Currency != "USD" { // 2×1 + 0.5×2
		t.Fatalf("cost = %+v, want 3 USD", st.Cost)
	}
}

func TestBillingNotPricedReasons(t *testing.T) {
	usage := `,"usage":{"input_tokens":1}`
	for name, cfg := range map[string]string{
		"no upstream":    `{"usage":{"input_tokens":1}}`,
		"not in catalog": `{"upstream":"p/nope"` + usage + `}`,
		"no price":       `{"upstream":"p/free"` + usage + `}`,
	} {
		rec := &recorder{}
		ten := openTenant(t, rec, map[string]Profile{"e": {Driver: "echo", Config: json.RawMessage(cfg)}})
		s, _ := ten.Open(context.Background(), OpenOptions{Profile: "e", Mode: contract.Unary})
		s.Start()
		s.CloseInput()
		<-s.Done()
		_, st, _ := rec.only(t)
		if !errors.Is(st.Cost.Err, catalog.ErrNotPriced) || st.Cost.Amount != 0 || st.Cost.Price != nil {
			t.Errorf("%s: cost = %+v, want ErrNotPriced without price", name, st.Cost)
		}
	}
}
