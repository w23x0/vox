// Package engine 管理租户与会话的生命周期：创建、取消、超时、用量/延迟钩子。
//
// 没有全局单例：一切运行时状态挂在 Engine → Tenant → Session 这棵树上，
// context 也沿这棵树派生，取消任何一层都会级联到下面所有会话和上游连接。
// 本机模式只是"只有一个租户"的特例。
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/w23x0/Vox/catalog"
	"github.com/w23x0/Vox/contract"
)

var (
	ErrUnknownTenant   = errors.New("engine: unknown tenant")
	ErrUnknownProfile  = errors.New("engine: unknown profile")
	ErrTooManySessions = errors.New("engine: tenant session limit reached")
)

// Profile = driver 名 + 透传给 driver 的 JSON 配置；或者是一条路线（Route，见 route.go），
// 两者只能有一个。
type Profile struct {
	Driver string          `json:"driver,omitempty"`
	Config json.RawMessage `json:"config,omitempty"`
	Route  *RouteConfig    `json:"route,omitempty"`
	// Hidden：不出现在 Profiles() 列表里（也就不出现在 /v1/models、App 的模型列表、借给别的机器的列表里），
	// 只给路线当候选。同一个模型在本机和别的机器上各有一份时，对外只露路线这一个名字，
	// 调用方不用、也不该自己挑在哪台机器上调。按名字直接调仍然可以。
	Hidden bool `json:"hidden,omitempty"`
}

// TenantConfig 描述一个租户。
type TenantConfig struct {
	ID          string             `json:"id"`
	Profiles    map[string]Profile `json:"profiles"`
	MaxSessions int                `json:"max_sessions,omitempty"` // 0 = 不限
	// MyMachines 是「我自己的机器」（机器 ID）。经这些机器调模型算 own，经别的机器算 other。
	MyMachines []string `json:"my_machines,omitempty"`
}

// Engine 是内核实例。一个进程里可以有多个（测试、嵌入时很方便），彼此完全隔离。
type Engine struct {
	hooks    Hooks
	selector Selector
	cat      func() *catalog.Catalog // 计费查价用的模型目录
	ctx      context.Context         // 所有租户 ctx 的根；Close 取消它即可关停一切
	cancel   context.CancelFunc

	mu       sync.RWMutex
	tenants  map[string]*Tenant
	sessions sync.WaitGroup // 所有存活会话；Shutdown 用它等收尾完成
}

// Option 是 New 的可选参数。
type Option func(*Engine)

// WithCatalog 指定计费查价用的模型目录（比如宿主用 catalog.Build 拉了更新的数据）。
// 不指定时用编译进来的 catalog.Default()，第一次有会话结束时才解析。
func WithCatalog(c *catalog.Catalog) Option {
	return func(e *Engine) { e.cat = func() *catalog.Catalog { return c } }
}

// WithSelector 换掉默认的选路方法（LatencySelector）。安全等级的过滤在 Selector 之前，换不掉。
func WithSelector(s Selector) Option {
	return func(e *Engine) { e.selector = s }
}

// New 创建引擎。hooks 为 nil 时使用 NopHooks。
func New(hooks Hooks, opts ...Option) *Engine {
	if hooks == nil {
		hooks = NopHooks{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{hooks: hooks, selector: LatencySelector{}, cat: catalog.Default, ctx: ctx, cancel: cancel, tenants: map[string]*Tenant{}}
	for _, o := range opts {
		o(e)
	}
	return e
}

// cost 按目录给一次调用定价。顺序：先找价格（找到了就把币种、价格表带上，方便宿主排查），再看用量。
func (e *Engine) cost(upstream string, u contract.Usage, reported bool) Cost {
	var c Cost
	if upstream == "" {
		c.Err = fmt.Errorf("%w: profile declares no upstream model", catalog.ErrNotPriced)
		return c
	}
	provider, id, _ := strings.Cut(upstream, "/")
	m, ok := e.cat().Lookup(provider, id)
	switch {
	case !ok:
		c.Err = fmt.Errorf("%w: %s is not in the catalog", catalog.ErrNotPriced, upstream)
		return c
	case m.Price == nil:
		c.Err = fmt.Errorf("%w: %s has no price", catalog.ErrNotPriced, upstream)
		return c
	}
	c.Price, c.Currency = m.Price, m.Price.Currency
	if !reported {
		c.Err = ErrNoUsage
		return c
	}
	c.Amount, c.Err = m.Price.CostUsage(u)
	if c.Err != nil {
		c.Amount = 0
		c.Err = fmt.Errorf("%s: %w", upstream, c.Err)
	}
	return c
}

// AddTenant 按配置创建租户，并立即用各 driver 打开所有 profile（配置错误在启动时暴露）。
func (e *Engine) AddTenant(cfg TenantConfig) (*Tenant, error) {
	if cfg.ID == "" {
		return nil, errors.New("engine: tenant id is empty")
	}
	ps, err := openProfiles(cfg.Profiles, cfg.MyMachines)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if _, dup := e.tenants[cfg.ID]; dup {
		return nil, fmt.Errorf("engine: tenant %q already exists", cfg.ID)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	t := &Tenant{
		id: cfg.ID, e: e, ctx: ctx, cancel: cancel,
		max:       cfg.MaxSessions,
		stats:     &routeStats{m: map[string]*CandidateStats{}},
		upstreams: &routeStats{m: map[string]*CandidateStats{}},
		sessions:  map[string]*Session{},
	}
	t.set.Store(ps)
	e.tenants[cfg.ID] = t
	return t, nil
}

// openProfiles 用各 driver 打开全部 profile 并校验路线，得到一份新的 profileSet。
func openProfiles(profiles map[string]Profile, myMachines []string) (*profileSet, error) {
	models := make(map[string]boundModel, len(profiles))
	routes := map[string]RouteConfig{}
	for name, p := range profiles {
		if p.Route != nil {
			if p.Driver != "" || len(p.Config) > 0 {
				return nil, fmt.Errorf("engine: profile %q: route and driver are mutually exclusive", name)
			}
			if p.Hidden {
				return nil, fmt.Errorf("engine: profile %q: a route cannot be hidden (only its candidates can)", name)
			}
			routes[name] = *p.Route
			continue
		}
		d, ok := contract.Lookup(p.Driver)
		if !ok {
			return nil, fmt.Errorf("engine: profile %q: driver %q not compiled in (have %v)", name, p.Driver, contract.Drivers())
		}
		m, err := d.Open(p.Config)
		if err != nil {
			return nil, fmt.Errorf("engine: profile %q: %w", name, err)
		}
		models[name] = boundModel{driver: p.Driver, model: m, hidden: p.Hidden}
	}
	for name, rc := range routes {
		if len(rc.Candidates) == 0 {
			return nil, fmt.Errorf("engine: route %q has no candidates", name)
		}
		for _, c := range rc.Candidates {
			if _, ok := models[c]; !ok {
				// 路线不能嵌套路线：嵌套后安全等级和延迟统计都说不清是哪一段的。
				return nil, fmt.Errorf("engine: route %q: candidate %q is not a driver profile", name, c)
			}
		}
	}
	return &profileSet{models: models, routes: routes, mine: slices.Clone(myMachines)}, nil
}

// Replace 整体替换租户的 profile（模型和路线）与「我的机器」名单，不用关掉重建租户。
//
// 新配置先全部打开、校验，任何一个出错就整体不换（返回错误，旧配置照常可用）。
// 换上之后：已经开着的会话继续用它打开时选定的模型，直到结束；之后 Open 的会话用新配置。
// 选路的延迟统计按 profile 名保留，同名候选沿用原来的样本。
func (t *Tenant) Replace(profiles map[string]Profile, myMachines []string) error {
	ps, err := openProfiles(profiles, myMachines)
	if err != nil {
		return err
	}
	if t.ctx.Err() != nil {
		return fmt.Errorf("engine: tenant %q is closed", t.id)
	}
	t.set.Store(ps)
	return nil
}

// Tenant 按 ID 查租户。
func (e *Engine) Tenant(id string) (*Tenant, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	t, ok := e.tenants[id]
	return t, ok
}

// Shutdown 关停引擎：取消根 ctx，所有租户、会话、上游连接随之级联关闭，
// 然后等所有会话收尾完毕，或 ctx 到期（某个 driver 不理会取消时）。
func (e *Engine) Shutdown(ctx context.Context) error {
	e.cancel()
	done := make(chan struct{})
	go func() {
		e.sessions.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type boundModel struct {
	driver string
	model  contract.Model
	hidden bool
}

// profileSet 是租户某一时刻的全部 profile。创建后只读：Replace 换的是整份（原子地换指针），
// 不改旧的，所以拿到一份的人不用加锁，同一次操作里也应只取一次（t.profiles()），前后才一致。
type profileSet struct {
	models map[string]boundModel
	routes map[string]RouteConfig
	mine   []string // 「我的机器」，见 TenantConfig.MyMachines
}

// Tenant 是一个租户：自己的 profile 集合、会话表和会话上限。
type Tenant struct {
	id     string
	e      *Engine
	ctx    context.Context
	cancel context.CancelFunc
	set    atomic.Pointer[profileSet] // 当前的 profile，Replace 整体替换
	max    int
	stats  *routeStats
	// upstreams 按上游模型（Spec.Upstream）记本机直连厂商的延迟，见 UpstreamLatency。
	upstreams *routeStats

	mu       sync.Mutex
	sessions map[string]*Session
}

// ID 返回租户 ID。
func (t *Tenant) ID() string { return t.id }

// profiles 取当前这一份 profile。
func (t *Tenant) profiles() *profileSet { return t.set.Load() }

// ProfileInfo 是对外展示的 profile 摘要（不含配置，配置里可能有敏感项）。
type ProfileInfo struct {
	Name   string         `json:"name"`
	Driver string         `json:"driver,omitempty"`
	Spec   *contract.Spec `json:"spec,omitempty"` // 模型未声明能力时为 nil；路线取第一个声明了能力的候选
	Route  *RouteInfo     `json:"route,omitempty"`
}

// Profiles 列出租户可用的 profile。
func (t *Tenant) Profiles() []ProfileInfo { return t.profileInfos(t.profiles()) }

func (t *Tenant) profileInfos(ps *profileSet) []ProfileInfo {
	out := make([]ProfileInfo, 0, len(ps.models)+len(ps.routes))
	for n, m := range ps.models {
		if m.hidden {
			continue
		}
		out = append(out, ProfileInfo{Name: n, Driver: m.driver, Spec: specOf(m.model)})
	}
	for n, rc := range ps.routes {
		pi := ProfileInfo{Name: n, Route: t.routeInfo(ps, rc)}
		for _, c := range rc.Candidates {
			if pi.Spec = specOf(ps.models[c].model); pi.Spec != nil {
				break
			}
		}
		out = append(out, pi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Lendable 是给别的机器看的列表：替别的机器调只用本机自己的模型（见 pick），
// 所以只列不经别的机器就能调的；路线只报本机候选，Spec 也取自本机候选。
// 本机候选都是直连厂商，路线安全等级是 direct。
func (t *Tenant) Lendable() []ProfileInfo {
	ps := t.profiles()
	var out []ProfileInfo
	for _, pi := range t.profileInfos(ps) {
		ok, local := ps.lendable(pi.Name)
		if !ok {
			continue
		}
		if pi.Route != nil {
			ri := &RouteInfo{MinSecurity: pi.Route.MinSecurity}
			pi.Spec = nil
			for _, c := range pi.Route.Candidates {
				if slices.Contains(local, c.Profile) {
					ri.Candidates = append(ri.Candidates, c)
					if pi.Spec == nil {
						pi.Spec = specOf(ps.models[c.Profile].model)
					}
				}
			}
			pi.Route = ri
		}
		out = append(out, pi)
	}
	return out
}

// Profile 按名字查一个 profile 的摘要（隐藏的也查得到）。
func (t *Tenant) Profile(name string) (ProfileInfo, bool) {
	ps := t.profiles()
	if m, ok := ps.models[name]; ok {
		return ProfileInfo{Name: name, Driver: m.driver, Spec: specOf(m.model)}, true
	}
	if rc, ok := ps.routes[name]; ok {
		pi := ProfileInfo{Name: name, Route: t.routeInfo(ps, rc)}
		for _, c := range rc.Candidates {
			if pi.Spec = specOf(ps.models[c].model); pi.Spec != nil {
				break
			}
		}
		return pi, true
	}
	return ProfileInfo{}, false
}

// UpstreamLatency 返回本机直连某个上游模型（模型目录里的 "provider/id"，即 Spec.Upstream）最近的延迟统计。
// 所有本机直连、声明了这个上游的会话都会顺手记一份（口径同选路统计：第一帧输入到第一帧输出，
// 没有输入时是开会话到第一帧输出——实时模型的第一帧是上游就绪），Samples 为 0 表示还没测过。
func (t *Tenant) UpstreamLatency(upstream string) CandidateStats { return t.upstreams.get(upstream) }

// IssueToken 用 profile 的长期密钥签一张短期令牌（见 contract.TokenIssuer），交给替本机调模型的机器。
// 只认直连厂商的 driver profile：路线要先选路才知道是哪个模型，经别的机器调的模型密钥不在本机。
func (t *Tenant) IssueToken(ctx context.Context, profile string, o contract.TokenOptions) (contract.ShortToken, error) {
	ti, driver, err := t.tokenIssuer(profile)
	if err != nil {
		return contract.ShortToken{}, err
	}
	tok, err := ti.IssueToken(ctx, o)
	if err != nil {
		return contract.ShortToken{}, err
	}
	tok.Driver = driver
	return tok, nil
}

// CanIssueToken 报告 profile 能不能签短期令牌（不真的去签）。
func (t *Tenant) CanIssueToken(profile string) bool {
	_, _, err := t.tokenIssuer(profile)
	return err == nil
}

func (t *Tenant) tokenIssuer(profile string) (contract.TokenIssuer, string, error) {
	ps := t.profiles()
	bm, ok := ps.models[profile]
	if !ok {
		if _, isRoute := ps.routes[profile]; isRoute {
			return nil, "", fmt.Errorf("%w: %q is a route; tokens are issued by a single driver profile", contract.ErrNoToken, profile)
		}
		return nil, "", fmt.Errorf("%w: %q", ErrUnknownProfile, profile)
	}
	if s := specOf(bm.model); s != nil && s.Node != "" {
		return nil, "", fmt.Errorf("%w: %q is called on machine %s, its key is not here", contract.ErrNoToken, profile, s.Node)
	}
	ti, ok := bm.model.(contract.TokenIssuer)
	if !ok {
		return nil, "", fmt.Errorf("%w: %q (driver %s)", contract.ErrNoToken, profile, bm.driver)
	}
	return ti, bm.driver, nil
}

// Session 按 ID 查会话。
func (t *Tenant) Session(id string) (*Session, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.sessions[id]
	return s, ok
}

// Sessions 列出当前会话。
func (t *Tenant) Sessions() []SessionInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]SessionInfo, 0, len(t.sessions))
	for _, s := range t.sessions {
		out = append(out, s.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}

// Close 关停租户：它的所有会话被取消，并从引擎中移除。
func (t *Tenant) Close() {
	t.cancel()
	t.e.mu.Lock()
	delete(t.e.tenants, t.id)
	t.e.mu.Unlock()
}

func specOf(m contract.Model) *contract.Spec {
	if d, ok := m.(contract.Describer); ok {
		s := d.Spec()
		return &s
	}
	return nil
}

func upstreamOf(m contract.Model) string {
	if p := specOf(m); p != nil {
		return p.Upstream
	}
	return ""
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
