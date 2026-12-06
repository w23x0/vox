package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/w23x0/Vox/contract"
)

// 「B 直接看 A 的字」里给听的人准备的东西：听的人要知道 A 可能选哪几台中继（字就在那台的流入口上），
// 还要每台一张「只能量」的凭证去量它（那台把往返报给 A 选路）。选路仍只由 A 选，这里只是把候选告诉听的人。

// ListenRelay 是一台候选中继，给听的人用（见 node.ListenRelay）。
type ListenRelay struct {
	Profile string `json:"profile"` // 本机经这台调的 profile（第一个遇到的）
	Node    string `json:"node"`    // 那台的机器 ID
	URL     string `json:"url"`     // 那台的节点调用入口
	Probe   string `json:"-"`       // 往下分给听的人的「只能量」凭证（绑定听的人）
}

// ListenRelays 列出 name 背后能代送的中继，并给 holder（听的人的机器 ID）每台分一张到 notAfter 为止的
// 「只能量」凭证。name 是路线时看它的候选，是普通 profile 时看它自己，为空时看本租户经过的所有机器。
// 同一台机器只列一次；量过、说自己不能代送的跳过。一台都没有时返回 ErrNoRoute。
func (t *Tenant) ListenRelays(name, holder string, notAfter time.Time) ([]ListenRelay, error) {
	var profiles []string
	switch rc, isRoute := t.routes[name]; {
	case name == "":
		profiles = slices.Sorted(maps.Keys(t.models))
	case isRoute:
		profiles = rc.Candidates
	default:
		if _, ok := t.models[name]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
		}
		profiles = []string{name}
	}
	seen := map[string]bool{}
	var out []ListenRelay
	var errs []error
	for _, p := range profiles {
		bm := t.models[p]
		s := specOf(bm.model)
		if s == nil || s.Node == "" || seen[s.Node] {
			continue
		}
		d, ok := bm.model.(contract.ProbeDelegator)
		if !ok {
			continue
		}
		if st := t.stats.get(p); !st.ProbedAt.IsZero() && !st.Relay {
			continue
		}
		url, tok, err := d.DelegateProbe(holder, notAfter)
		if errors.Is(err, contract.ErrNoDelivery) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		seen[s.Node] = true
		out = append(out, ListenRelay{Profile: p, Node: s.Node, URL: url, Probe: tok})
	}
	if len(out) == 0 {
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
		return nil, fmt.Errorf("%w: %q: no machine that can deliver to listeners (relays are other machines reached by direct url)", ErrNoRoute, name)
	}
	return out, nil
}

// onlyListeners 把候选统计里听的人的往返收窄到 ids（nil = 不收窄）。
func onlyListeners(st CandidateStats, ids []string) CandidateStats {
	if ids == nil || st.ListenerRTT == nil {
		return st
	}
	m := make(map[string]time.Duration, len(ids))
	for _, id := range ids {
		if d, ok := st.ListenerRTT[id]; ok {
			m[id] = d
		}
	}
	st.ListenerRTT = m
	return st
}
