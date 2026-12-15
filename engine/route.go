package engine

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// 选路：一个「路线 profile」列出几个候选 profile（同一个模型挂在多个渠道下，各有各的地址和密钥），
// 开会话时内核挑一个。App 只认路线 profile 的名字，不决定这次走哪个渠道。
//
//	"translate": {"route": {"candidates": ["channel-a/model", "channel-b/model"]}}
//
// 谁先谁后交给 Selector，默认按实测首字延迟。会话开始之后不再换：输入已经交出去了，换路在下一个会话生效。

// RouteConfig 是路线 profile 的配置。
type RouteConfig struct {
	Candidates []string `json:"candidates"`
}

// ErrNoRoute：路线里没有能用的候选（Selector 一个都没留下）。
var ErrNoRoute = errors.New("engine: no usable route")

// Candidate 是交给 Selector 排序的一个候选。
type Candidate struct {
	Profile string `json:"profile"`
	CandidateStats
}

// CandidateStats 是一个候选最近的表现。
type CandidateStats struct {
	// Latency 是首字延迟的指数滑动平均；Samples 为 0 时无意义。
	Latency  time.Duration `json:"latency"`
	Samples  int           `json:"samples"`
	LastUsed time.Time     `json:"last_used,omitzero"`
	// Failures 是连续失败次数（会话没输出内容就出错），成功一次清零。
	Failures int       `json:"failures,omitempty"`
	FailedAt time.Time `json:"failed_at,omitzero"`
}

// Selector 决定候选的先后。返回的第一个就是这次用的；可以丢掉不想用的（全丢掉则开会话失败）。
// 必须快、不阻塞：它在开会话的路径上同步调用。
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
	if s.Samples == 0 {
		s.Latency = d
	} else {
		s.Latency = time.Duration(ewmaWeight*float64(d) + (1-ewmaWeight)*float64(s.Latency))
	}
	s.Samples++
	s.LastUsed = at
	s.Failures = 0
}

func (r *routeStats) fail(profile string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.entry(profile)
	s.Failures++
	s.FailedAt = at
	s.LastUsed = at
}

// pick 为一次会话选定模型：普通 profile 直接用；路线 profile 交给 Selector 排序，用排第一的。
// 返回实际用的 profile 名（路线时是候选名）。ps 是调用方取好的那一份 profile。
func (t *Tenant) pick(ps *profileSet, name string) (used string, bm boundModel, err error) {
	rc, isRoute := ps.routes[name]
	if !isRoute {
		bm, ok := ps.models[name]
		if !ok {
			return "", boundModel{}, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
		}
		return name, bm, nil
	}
	cands := make([]Candidate, 0, len(rc.Candidates))
	for _, c := range rc.Candidates {
		cands = append(cands, Candidate{Profile: c, CandidateStats: t.stats.get(c)})
	}
	for _, c := range t.e.selector.Order(name, cands) {
		if !slices.Contains(rc.Candidates, c.Profile) {
			continue // Selector 不能塞进路线以外的 profile
		}
		return c.Profile, ps.models[c.Profile], nil
	}
	return "", boundModel{}, fmt.Errorf("%w: %q: selector returned no candidate", ErrNoRoute, name)
}

// RouteInfo 是路线 profile 对外展示的样子（App 据此显示有哪些路可走）。
type RouteInfo struct {
	Candidates []Candidate `json:"candidates"`
}

func (t *Tenant) routeInfo(rc RouteConfig) *RouteInfo {
	ri := &RouteInfo{}
	for _, c := range rc.Candidates {
		ri.Candidates = append(ri.Candidates, Candidate{Profile: c, CandidateStats: t.stats.get(c)})
	}
	return ri
}
