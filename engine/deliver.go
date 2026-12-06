package engine

// 「A 说的话到 B 看到的字」（docs/ROADMAP.md「A 说的话到 B 看到的字（讨论中）」）在内核里的部分：
//
//   - 谁连厂商，字就回到谁那里。所以带收字方开会话时，先在候选里挑由谁调（记 X），再由 X 把字推给收字方。
//   - 候选就是路线里原有的那些：本机（X = A）、借来的中继（X = R）、收字方自己的机器（X = B，A 把声音交给 B）。
//     和只有一端时是同一套选路，只是排序看整段：T(X) = 本机到 X + X 出第一个字 + X 到收字方（多个收字方取最慢的那个）。
//   - 硬约束不变：安全等级过滤、替别人调只用本机模型（Lent）。缺数据的候选排在有数据的后面，按配置顺序，
//     所以没量过时默认本机调（不用中继）。开会话时后台补量，下一次就按实测选。
//   - X = 本机：会话自己开到每个收字方的推字连接；X = 别的机器：准备时把委托（往下分给 X 的送字凭证 + 来源证明）
//     交给它，由它推；委托短期，会话还在时由模型在过期前换发新的（PrepareOptions.Renew）。
//     字照样回到本机的订阅者（本机的悬浮字幕、虚拟麦克风照常）。

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// DeliverTTL 是交给别的机器的委托的有效期。收字方按凭证到期断开；比它长的会话由模型在过期前续上
// （contract.PrepareOptions.Renew，node driver 在过了一半时续），所以它不用盖住一次会话，
// 只要比续期的间隔长出足够的余量。比收字方签的原凭证（App 默认 90 天）短得多，泄露了也只管这么久。
const DeliverTTL = 12 * time.Hour

// deliverStale：收字方相关的往返多久没量就在开会话时后台再量一次。
const deliverStale = time.Minute

// deliverStats 记收字方相关的往返：本机到每个收字方、每个候选（第一跳的机器）到每个收字方。
type deliverStats struct {
	mu     sync.Mutex
	recv   map[string]time.Duration            // 本机 → 收字方
	down   map[string]map[string]time.Duration // 候选 profile → 收字方 → 往返
	probed map[string]time.Time                // 路线 → 上次后台量的时间
}

func (d *deliverStats) setRecv(node string, rtt time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.recv == nil {
		d.recv = map[string]time.Duration{}
	}
	d.recv[node] = ewma(d.recv[node], rtt, btoi(d.recv[node] != 0))
}

func (d *deliverStats) setDown(profile, node string, rtt time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down == nil {
		d.down = map[string]map[string]time.Duration{}
	}
	m := d.down[profile]
	if m == nil {
		m = map[string]time.Duration{}
		d.down[profile] = m
	}
	m[node] = ewma(m[node], rtt, btoi(m[node] != 0))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// due 报告这条路线该不该再量一次（并记下现在量了）。
func (d *deliverStats) due(route string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.probed == nil {
		d.probed = map[string]time.Time{}
	}
	if now.Sub(d.probed[route]) < deliverStale {
		return false
	}
	d.probed[route] = now
	return true
}

// legsFor 估一个候选的整段：缺任何一段时 ok 为 false（缺的段不能当 0）。
func (t *Tenant) legsFor(c Candidate, recv []contract.Receiver) (Legs, bool) {
	model := c.Model
	if c.ModelSamples == 0 {
		h, ok := t.models[c.Profile].model.(contract.LatencyHint)
		if !ok {
			return Legs{}, false
		}
		if model, ok = h.FirstTextHint(); !ok {
			return Legs{}, false
		}
	}
	l := Legs{Model: model, Down: map[string]time.Duration{}}
	if c.Node != "" {
		if c.RTTSamples == 0 {
			return Legs{}, false
		}
		l.Up = c.RTT / 2
	}
	t.dstats.mu.Lock()
	defer t.dstats.mu.Unlock()
	for _, r := range recv {
		n := r.Node()
		var rtt time.Duration
		var ok bool
		switch {
		case c.Node == n: // X 就是收字方：没有最后一段
			ok = true
		case c.Node == "":
			rtt, ok = t.dstats.recv[n]
		default:
			rtt, ok = t.dstats.down[c.Profile][n]
		}
		if !ok {
			return Legs{}, false
		}
		l.Down[n] = rtt / 2
	}
	return l, true
}

// deliverOrder 按整段延迟排候选：最近失败还在冷却的最后；有完整数据的按 T(X)（Legs.Total）从小到大；
// 缺数据的放中间、保持配置顺序（本机候选在前，没量过时就是本机调）。
func (t *Tenant) deliverOrder(cands []Candidate, recv []contract.Receiver) []Candidate {
	now := time.Now()
	type ranked struct {
		c     Candidate
		rank  int
		total time.Duration
	}
	rs := make([]ranked, len(cands))
	for i, c := range cands {
		r := ranked{c: c, rank: 1}
		switch l, ok := t.legsFor(c, recv); {
		case c.Failures > 0 && now.Sub(c.FailedAt) < 30*time.Second:
			r.rank = 2
		case ok:
			r.rank, r.total = 0, l.Total()
		}
		rs[i] = r
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].rank != rs[j].rank {
			return rs[i].rank < rs[j].rank
		}
		return rs[i].rank == 0 && rs[i].total < rs[j].total
	})
	out := make([]Candidate, len(rs))
	for i, r := range rs {
		out[i] = r.c
	}
	return out
}

// delegations 生成交给机器 node 的委托（node 就是要调模型的那台）。
func delegations(recv []contract.Receiver, node string) ([]contract.Delegation, error) {
	out := make([]contract.Delegation, 0, len(recv))
	for _, r := range recv {
		d, err := r.Delegate(node)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// probeDeliver 在后台量这条路线和收字方相关的往返：本机到每个收字方；每个经别的机器调的候选到本机、它到每个收字方。
// 量不到的不记（ping 不通不等于调不通）。
func (t *Tenant) probeDeliver(route string, profiles []string, recv []contract.Receiver) {
	if !t.dstats.due(route, time.Now()) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(t.ctx, ProbeTimeout)
		defer cancel()
		var wg sync.WaitGroup
		for _, r := range recv {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if rtt, err := r.Ping(ctx); err == nil {
					t.dstats.setRecv(r.Node(), rtt)
				}
			}()
		}
		for _, p := range profiles {
			bm := t.models[p]
			s := specOf(bm.model)
			dp, ok := bm.model.(contract.DeliverProber)
			if s == nil || s.Node == "" || !ok {
				continue
			}
			ds, err := delegations(recv, s.Node)
			if err != nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				rtt, down, err := dp.ProbeDeliver(ctx, ds)
				if err != nil {
					return
				}
				t.stats.sampleRTT(p, rtt, time.Now())
				for n, d := range down {
					t.dstats.setDown(p, n, d)
				}
			}()
		}
		wg.Wait()
	}()
}

// startPush：本机调时，会话开到每个收字方的推字连接，把文本和控制帧（错误帧除外，错误由各自的会话报）推过去。
// 一个收字方连不上或中途断开只影响它自己，结果记在 Deliveries 里。
func (s *Session) startPush() {
	var wg sync.WaitGroup
	for _, r := range s.push {
		sub := s.out.Subscribe(queue.Reliable, pushBuf, contract.KindText, contract.KindControl)
		wg.Go(func() { s.pushTo(r, sub) })
	}
	go func() { wg.Wait(); close(s.pushEnd) }()
}

// PushDone 在本机推字全部结束后关闭（每个收字方都确认收完、出错，或会话结束后过了 pushGrace）；
// 之后 Deliveries 是最终结果。没有本机推字的会话 Start 之后立即关闭。Start 之前调用会一直等到 Start。
//
// 会话的 Done 不等推字：字已经出完了，收字方确认慢不该拖住会话本身。
func (s *Session) PushDone() <-chan struct{} { return s.pushEnd }

// pushGrace：会话结束后推字还能用多久（送完剩下的字、等收字方确认）。
const pushGrace = 10 * time.Second

// pushBuf：推字的缓冲（帧数）。文本小，收字方慢时宁可等也不丢。
const pushBuf = 512

func (s *Session) pushTo(r contract.Receiver, sub *hub.Subscription) {
	defer sub.Close()
	// 不用会话 ctx：会话一结束它就取消了，而最后几个字和收尾还在路上。会话结束后再给 pushGrace，
	// 收字方卡住也不会一直挂着。
	ctx, cancel := context.WithCancel(s.t.ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, func() { time.AfterFunc(pushGrace, cancel) })
	defer stop()
	p, err := r.Open(ctx)
	if err != nil {
		s.setPushErr(r.Node(), err)
		return
	}
	for f := range sub.C() {
		if f.IsControl(contract.CtlError) {
			continue
		}
		if err := p.Push(ctx, f); err != nil {
			s.setPushErr(r.Node(), err)
			p.Close()
			return
		}
	}
	if err := sub.Err(); err != nil { // 推得太慢被踢（hub.ErrSlowConsumer）
		s.setPushErr(r.Node(), err)
		p.Close()
		return
	}
	s.setPushErr(r.Node(), p.Close())
}

func (s *Session) setPushErr(node string, err error) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if s.pushErr == nil {
		s.pushErr = map[string]error{}
	}
	if _, had := s.pushErr[node]; !had || err != nil {
		s.pushErr[node] = err
	}
}

// Deliveries 返回本机推字的每个收字方的结果（键是机器 ID，nil 表示没出错）。只有本机调、且带了收字方时才有；
// 交给别的机器调时由那台推，这里没有。还在推的收字方可能还没有条目，最终结果在 PushDone 之后。
func (s *Session) Deliveries() map[string]error {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	out := make(map[string]error, len(s.pushErr))
	for k, v := range s.pushErr {
		out[k] = v
	}
	return out
}

func receiverIDs(recv []contract.Receiver) []string {
	out := make([]string, 0, len(recv))
	for _, r := range recv {
		out = append(out, r.Node())
	}
	return slices.Clip(out)
}
