package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
)

// 选路：一个「路线 profile」列出几个候选 profile（本机直连厂商、经自己的另一台机器、经朋友的节点……），
// 开会话时内核挑一个。App 只认路线 profile 的名字，不知道、也不决定这次在哪台机器上调。
//
//	"translate": {"route": {"candidates": ["direct", "via-home"], "min_security": "own"}}
//
// 规则分两层：安全等级是硬约束（低于 min_security 的候选一律不用，选法改不了这一条）；
// 剩下的谁先谁后交给 Selector，默认按实测首字延迟。挑中的候选如果能先准备（contract.Preparer，
// 比如连远端节点），准备失败就换下一个——这时调用方的输入还一帧都没读，换路对它不可见。
// 会话开始之后不再换路：输入已经交出去了。换路在下一个会话生效。

// RouteConfig 是路线 profile 的配置。
type RouteConfig struct {
	Candidates []string `json:"candidates"`
	// MinSecurity：最低安全等级（direct / own / other），空 = 不限。
	MinSecurity contract.Security `json:"min_security,omitempty"`
}

// ErrNoRoute：路线里没有一个候选能用（都低于安全等级，或都准备失败）。
var ErrNoRoute = errors.New("engine: no usable route")

// PrepareTimeout 是准备一个候选（连远端节点、握手、远端开会话）的上限。
const PrepareTimeout = 10 * time.Second

// Candidate 是交给 Selector 排序的一个候选。
type Candidate struct {
	Profile  string            `json:"profile"`
	Node     string            `json:"node,omitempty"` // 第一跳的机器；空 = 本机
	Security contract.Security `json:"security"`       // 按第一跳算的安全等级（准备后可能更低，见 Route）
	CandidateStats
}

// CandidateStats 是一个候选最近的表现。
type CandidateStats struct {
	// Latency 是首字延迟的指数滑动平均；Samples 为 0 时无意义。
	Latency  time.Duration `json:"latency"`
	Samples  int           `json:"samples"`
	LastUsed time.Time     `json:"last_used,omitzero"`
	// Failures 是连续失败次数（准备失败，或会话没出一帧就出错），成功一次清零。
	Failures int       `json:"failures,omitempty"`
	FailedAt time.Time `json:"failed_at,omitzero"`

	// 下面两项把一条线路拆成段，给「B 直接看 A 的字」按整段选由哪台调用（见 Legs）。
	// Latency 是调用方整体感受到的；这两项各量一段，互不推算。

	// Model 是「真正调模型的那台：收到第一帧输入 → 出第一个字」的滑动平均，不含本机到那台的网络。
	// 本机调的就是本机量的；经别的机器调的用那台自己报的。ModelSamples 为 0 时无意义。
	Model        time.Duration `json:"model,omitempty"`
	ModelSamples int           `json:"model_samples,omitempty"`
	// RTT 是本机到第一跳那台机器的往返时间（ping 量的中位数，滑动平均）；本机调的候选没有这一段。
	RTT        time.Duration `json:"rtt,omitempty"`
	RTTSamples int           `json:"rtt_samples,omitempty"`
	RTTAt      time.Time     `json:"rtt_at,omitzero"`
}

// Selector 决定候选的先后。拿到的候选都已满足安全等级；返回的顺序就是尝试的顺序，
// 可以丢掉不想试的（全丢掉则开会话失败）。必须快、不阻塞：它在开会话的路径上同步调用。
type Selector interface {
	Order(route string, cands []Candidate) []Candidate
}

// LatencySelector 是默认的选法：
//   - 最近失败过、还在冷却期的候选排到最后（不是去掉：别的都不行时还得试它）；
//   - 没测过、或太久没用（数据过时）的候选先试一次，让每条路都有实测数据；
//   - 其余按首字延迟从低到高。
type LatencySelector struct {
	Cooldown time.Duration // 零值 30 秒
	Stale    time.Duration // 零值 10 分钟
	Now      func() time.Time
}

func (s LatencySelector) Order(_ string, cands []Candidate) []Candidate {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	cool, stale := s.Cooldown, s.Stale
	if cool == 0 {
		cool = 30 * time.Second
	}
	if stale == 0 {
		stale = 10 * time.Minute
	}
	t := now()
	rank := func(c Candidate) int {
		switch {
		case c.Failures > 0 && t.Sub(c.FailedAt) < cool:
			return 2
		case c.Samples == 0 || t.Sub(c.LastUsed) > stale:
			return 0
		default:
			return 1
		}
	}
	out := slices.Clone(cands)
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		if ri == 1 {
			return out[i].Latency < out[j].Latency
		}
		if ri == 2 {
			return out[i].FailedAt.Before(out[j].FailedAt)
		}
		return false // 没测过的保持配置里的顺序
	})
	return out
}

// routeStats 记每个 profile 的表现（按租户分）。所有会话都记，不只是经路线开的：
// 直接用某个候选 profile 的会话也是这条路的实测数据。
type routeStats struct {
	mu sync.Mutex
	m  map[string]*CandidateStats
}

// ewmaWeight 是新样本的权重。0.5 让一次明显变慢就能翻转选择（B 变慢后下一个会话就换路）。
const ewmaWeight = 0.5

func (r *routeStats) get(profile string) CandidateStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.m[profile]; s != nil {
		return *s
	}
	return CandidateStats{}
}

func (r *routeStats) entry(profile string) *CandidateStats {
	s := r.m[profile]
	if s == nil {
		s = &CandidateStats{}
		r.m[profile] = s
	}
	return s
}

func (r *routeStats) sample(profile string, d time.Duration, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.entry(profile)
	s.Latency = ewma(s.Latency, d, s.Samples)
	s.Samples++
	s.LastUsed = at
	s.Failures = 0
}

func (r *routeStats) sampleModel(profile string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.entry(profile)
	s.Model = ewma(s.Model, d, s.ModelSamples)
	s.ModelSamples++
}

func (r *routeStats) sampleRTT(profile string, d time.Duration, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.entry(profile)
	s.RTT = ewma(s.RTT, d, s.RTTSamples)
	s.RTTSamples++
	s.RTTAt = at
}

func ewma(old, d time.Duration, samples int) time.Duration {
	if samples == 0 {
		return d
	}
	return time.Duration(ewmaWeight*float64(d) + (1-ewmaWeight)*float64(old))
}

func (r *routeStats) fail(profile string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.entry(profile)
	s.Failures++
	s.FailedAt = at
	s.LastUsed = at
}

// hopSecurity：第一跳的安全等级。node 为空是本机；在「我的机器」名单里是自己的；否则是别人的。
func (t *Tenant) hopSecurity(node string) contract.Security {
	switch {
	case node == "":
		return contract.SecurityDirect
	case slices.Contains(t.mine, node):
		return contract.SecurityOwn
	default:
		return contract.SecurityOther
	}
}

// routeOf 算出一个（准备好的）模型的路线。prepared 报的安全等级是相对远端节点说的
// （远端直连厂商就是 direct），整条路线取两段里较弱的那个。
func (t *Tenant) routeOf(m contract.Model, p contract.Prepared) contract.Route {
	var first string
	if s := specOf(m); s != nil {
		first = s.Node
	}
	r := contract.Route{Node: first, Security: t.hopSecurity(first)}
	if p != nil {
		pr := p.Route()
		if pr.Node != "" {
			r.Node = pr.Node
		}
		if pr.Security != contract.SecurityUnknown {
			r.Security = min(r.Security, pr.Security)
		}
	}
	return r
}

// pick 为一次会话选定模型：普通 profile 直接用（能准备就先准备）；路线 profile 按安全等级过滤、
// 交给 Selector 排序，依次尝试。返回实际用的 profile 名（路线时是候选名）。
func (t *Tenant) pick(ctx context.Context, name string, o OpenOptions) (used string, bm boundModel, p contract.Prepared, prepDur time.Duration, err error) {
	rc, isRoute := t.routes[name]
	if !isRoute {
		bm, ok := t.models[name]
		if !ok {
			return "", boundModel{}, nil, 0, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
		}
		if s := specOf(bm.model); s != nil && o.Lent && s.Node != "" {
			return "", boundModel{}, nil, 0, fmt.Errorf("%w: %q goes through machine %s; calls from other machines only use this machine's own models", ErrNoRoute, name, s.Node)
		}
		p, d, err := t.prepare(ctx, name, bm, o)
		return name, bm, p, d, err
	}
	var cands []Candidate
	for _, c := range rc.Candidates {
		var node string
		if s := specOf(t.models[c].model); s != nil {
			node = s.Node
		}
		sec := t.hopSecurity(node)
		if sec < rc.MinSecurity {
			continue
		}
		if o.Lent && node != "" {
			// 替别的机器调只用本机自己的模型（自己的密钥、免费模型），不再转给别的机器：
			// 路由只由发起的那台选；转出去等于替它选路、把它的内容交给它没允许过的机器，还会兜圈子。
			continue
		}
		cands = append(cands, Candidate{Profile: c, Node: node, Security: sec, CandidateStats: t.stats.get(c)})
	}
	if len(cands) == 0 {
		return "", boundModel{}, nil, 0, fmt.Errorf("%w: %q: no candidate meets security %s (calls from other machines only use this machine's own models)", ErrNoRoute, name, rc.MinSecurity)
	}
	var order []Candidate
	if len(o.Deliver) > 0 {
		// 带收字方：按整段延迟排（见 deliver.go）。顺手在后台补量，下一次按实测选。
		t.probeDeliver(name, rc.Candidates, o.Deliver)
		order = t.deliverOrder(cands, o.Deliver)
	} else {
		order = t.e.selector.Order(name, cands)
	}
	var errs []error
	for _, c := range order {
		bm := t.models[c.Profile]
		if !slices.Contains(rc.Candidates, c.Profile) {
			continue // Selector 不能塞进路线以外的 profile
		}
		p, d, err := t.prepare(ctx, c.Profile, bm, o)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.Profile, err))
			continue
		}
		if r := t.routeOf(bm.model, p); r.Security < rc.MinSecurity {
			// 远端自己又经别人的节点转了一手（现在的节点替人调不再转，防的是老版本或别的实现），整条路线不够安全。
			if p != nil {
				p.Close()
			}
			errs = append(errs, fmt.Errorf("%w: %s: route security %s is below %s", ErrNoRoute, c.Profile, r.Security, rc.MinSecurity))
			continue
		}
		return c.Profile, bm, p, d, nil
	}
	if len(errs) == 0 {
		return "", boundModel{}, nil, 0, fmt.Errorf("%w: %q: selector returned no candidate", ErrNoRoute, name)
	}
	// 只有一个候选时把它的错误原样交出去（网关按它选状态码）；多个时合在一起。
	if len(errs) == 1 {
		return "", boundModel{}, nil, 0, errs[0]
	}
	return "", boundModel{}, nil, 0, fmt.Errorf("%w: %q: %w", ErrNoRoute, name, errors.Join(errs...))
}

func (t *Tenant) prepare(ctx context.Context, name string, bm boundModel, o OpenOptions) (contract.Prepared, time.Duration, error) {
	po := contract.PrepareOptions{Mode: o.Mode, Params: o.Params, Thread: o.Thread}
	if sp := specOf(bm.model); sp != nil && sp.Node != "" {
		// 经别的机器调：字由那台推，把每个收字方的委托交给它。
		if len(o.Deliver) > 0 {
			ds, err := delegations(o.Deliver, sp.Node)
			if err != nil {
				return nil, 0, err
			}
			po.Deliver = ds
		}
		// 续期按那台手上现在的那组重新分：说话中途换过收字方（Session.SetDeliver）就跟着变，开始时没带、中途加的也续。
		rs := o.rset
		if rs == nil {
			rs = &remoteSet{recv: o.Deliver}
		}
		po.Renew = func() ([]contract.Delegation, error) { return delegations(rs.get(), sp.Node) }
	}
	pr, ok := bm.model.(contract.Preparer)
	if !ok {
		if po.Deliver != nil {
			return nil, 0, fmt.Errorf("engine: %s cannot deliver text to receivers", name)
		}
		return nil, 0, nil
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, PrepareTimeout)
	defer cancel()
	p, err := pr.Prepare(pctx, po)
	if err != nil {
		t.stats.fail(name, time.Now())
		return nil, 0, err
	}
	return p, time.Since(start), nil
}

// RouteInfo 是路线 profile 对外展示的样子（App 据此显示有哪些路可走）。
type RouteInfo struct {
	MinSecurity contract.Security `json:"min_security,omitempty"`
	Candidates  []Candidate       `json:"candidates"`
}

func (t *Tenant) routeInfo(rc RouteConfig) *RouteInfo {
	ri := &RouteInfo{MinSecurity: rc.MinSecurity}
	for _, c := range rc.Candidates {
		var node string
		if s := specOf(t.models[c].model); s != nil {
			node = s.Node
		}
		ri.Candidates = append(ri.Candidates, Candidate{Profile: c, Node: node, Security: t.hopSecurity(node), CandidateStats: t.stats.get(c)})
	}
	return ri
}

// lendable：别的机器来调时能用的部分。普通 profile 要不经别的机器；路线只留本机候选，一个都没有就不能借。
func (t *Tenant) lendable(name string) (bool, []string) {
	if bm, ok := t.models[name]; ok {
		s := specOf(bm.model)
		return s == nil || s.Node == "", nil
	}
	rc, ok := t.routes[name]
	if !ok {
		return false, nil
	}
	var local []string
	for _, c := range rc.Candidates {
		if s := specOf(t.models[c].model); s == nil || s.Node == "" {
			local = append(local, c)
		}
	}
	return len(local) > 0, local
}
