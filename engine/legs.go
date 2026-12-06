package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
)

// 「B 直接看 A 的字」按整段延迟挑由哪台调模型（见 docs/ROADMAP.md 同名一节、SCENARIOS 第 9 节）。
// 这里只管「测」：把一条线路拆成三段，各自量——
//
//	Up    A → 调模型的那台      ：A ping 那台（Tenant.Probe），往返折半
//	Model 那台出第一个字        ：那台自己量的（会话里 contract.Timed 回报，或 list/describe 里报的）
//	Down  那台 → 每个听的人      ：听的人自己 ping 那台（node.Ping，凭 A 往下分的「只能量」凭证），往返折半
//
// 三段分开量而不是拿整体延迟去减，是因为听的人那一段 A 根本感受不到：字不经过 A。
// 听的人 ping 候选中继时由中继记下往返，A 量中继时一并带回（contract.Prober）；按它怎么选见 orderDeliver。
// 单程按往返折半算：两个方向的路一般对称，
// 不对称的部分我们也没有可靠的办法单独量（要对时）。

// Legs 是一条线路的三段（单程）。
type Legs struct {
	Up    time.Duration `json:"up"`    // 发起方 → 调模型的那台；本机调为 0
	Model time.Duration `json:"model"` // 那台收到第一帧输入 → 出第一个字
	// Down 是那台 → 每个听的人，键是听的人的机器 ID。没有听的人（只有一端的情况）为空。
	Down map[string]time.Duration `json:"down,omitempty"`
}

// Total 是从发起方开口到听的人看到第一个字，听的人取平均（选路按它，理由见 orderDeliver）。
func (l Legs) Total() time.Duration {
	if len(l.Down) == 0 {
		return l.Up + l.Model
	}
	var sum time.Duration
	for _, d := range l.Down {
		sum += d
	}
	return l.Up + l.Model + sum/time.Duration(len(l.Down))
}

// Worst 是到最慢的那个听的人看到第一个字（给人看，不用来选路）。
func (l Legs) Worst() time.Duration {
	var down time.Duration
	for _, d := range l.Down {
		down = max(down, d)
	}
	return l.Up + l.Model + down
}

// LegsOf 用一个候选的统计和听的人报来的往返时间（到这个候选的调模型那台）拼出三段。
// 还缺数据（那台没出过字、或经别的机器调却没 ping 过）时 ok 为 false：缺的段不能当 0 算。
func LegsOf(c Candidate, downRTT map[string]time.Duration) (Legs, bool) {
	if c.ModelSamples == 0 {
		return Legs{}, false
	}
	l := Legs{Model: c.Model}
	if c.Node != "" {
		if c.RTTSamples == 0 {
			return Legs{}, false
		}
		l.Up = c.RTT / 2
	}
	if len(downRTT) > 0 {
		l.Down = make(map[string]time.Duration, len(downRTT))
		for id, d := range downRTT {
			l.Down[id] = d / 2
		}
	}
	return l, true
}

// ProbeResult 是 Probe 量一个候选的结果。
type ProbeResult struct {
	Profile string        `json:"profile"`
	Node    string        `json:"node"`
	RTT     time.Duration `json:"rtt,omitempty"`
	// Relay / Listeners 是那台顺带报的（contract.Prober）：能不能代送、听的人到它的往返。
	Relay     bool                     `json:"relay,omitempty"`
	Listeners map[string]time.Duration `json:"listeners,omitempty"`
	Error     string                   `json:"error,omitempty"`
}

// ProbeTimeout 是量一个候选的上限（含连接、握手、几次往返）。
const ProbeTimeout = 10 * time.Second

// Probe 量本机到 name 背后每台机器的往返时间，记进选路统计（CandidateStats.RTT）。
// name 是路线时量它所有经别的机器调的候选（并发量），是普通 profile 时量它自己；本机调的候选没有这一段，跳过。
// 量不到（对方不在线、是不认 ping 的老版本）只记在结果里，不算这条路失败：ping 不通不等于调不通。
func (t *Tenant) Probe(ctx context.Context, name string) ([]ProbeResult, error) {
	var profiles []string
	if rc, ok := t.routes[name]; ok {
		profiles = rc.Candidates
	} else if _, ok := t.models[name]; ok {
		profiles = []string{name}
	} else {
		return nil, fmt.Errorf("%w: %q", ErrUnknownProfile, name)
	}
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		out []ProbeResult
	)
	for _, p := range profiles {
		bm := t.models[p]
		s := specOf(bm.model)
		pg, ok := bm.model.(contract.Pinger)
		pr, isProber := bm.model.(contract.Prober)
		if s == nil || s.Node == "" || !(ok || isProber) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
			defer cancel()
			r := ProbeResult{Profile: p, Node: s.Node}
			if isProber {
				t.stats.probeTried(p, time.Now())
				rep, err := pr.Probe(pctx)
				if err != nil {
					r.Error = err.Error()
				} else {
					r.RTT, r.Relay, r.Listeners = rep.RTT, rep.Relay, rep.Listeners
					now := time.Now()
					t.stats.sampleRTT(p, rep.RTT, now)
					t.stats.probed(p, rep, now)
				}
			} else if rtt, err := pg.Ping(pctx); err != nil {
				r.Error = err.Error()
			} else {
				r.RTT = rtt
				t.stats.sampleRTT(p, rtt, time.Now())
			}
			mu.Lock()
			out = append(out, r)
			mu.Unlock()
		}()
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b ProbeResult) int {
		return slices.Index(profiles, a.Profile) - slices.Index(profiles, b.Profile)
	})
	if len(out) == 0 {
		return nil, ErrNothingToProbe
	}
	return out, nil
}

// ErrNothingToProbe：name 背后没有经别的机器调的候选（全在本机调），没有可量的网络段。
var ErrNothingToProbe = errors.New("engine: nothing to probe (all candidates are local)")

// ModelLatency 是本机自己调 name 时「出第一个字」的表现，给别的机器看（节点 list / describe 里报）：
// 替别人调只用本机自己的模型，所以只看本机候选；路线取本机候选里最快的那个（本机选路也会偏向它）。
// 没调过时 samples 为 0。
func (t *Tenant) ModelLatency(name string) (d time.Duration, samples int) {
	ok, local := t.lendable(name)
	if !ok {
		return 0, 0
	}
	if local == nil {
		local = []string{name}
	}
	for _, p := range local {
		s := t.stats.get(p)
		if s.ModelSamples == 0 {
			continue
		}
		if samples == 0 || s.Model < d {
			d, samples = s.Model, s.ModelSamples
		}
	}
	return d, samples
}
