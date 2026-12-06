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
	"errors"
	"fmt"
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

// 推字和送字情况（每个收字方送没送到）：
//   - 本机调时，会话自己给每个收字方开一路推字（pushTo），一路连不上或中途断开只影响它自己。
//   - 别的机器调时由那台推；那台的会话同样记每个收字方的情况，作为 CtlDeliver 控制帧经调用连接带回来，
//     本机会话在 output.Put 里记下、照样发给本机的订阅者。所以不管谁推，发起方看到的都是每个收字方的实际情况。
//   - 说话中途换收字方（SetDeliver）：本机调时直接开、停对应的那一路；别的机器调时把整组新委托交给那台。不换由谁调。

// ErrSessionEnded：会话已经结束，不能再换收字方。
var ErrSessionEnded = errors.New("engine: session has ended")

// pushRun 是本机推给一个收字方的一路。
type pushRun struct {
	r   contract.Receiver
	sub *hub.Subscription
}

// startDeliver 在 Start 时调用：每个收字方先记成「连接中」，本机调时开推。
func (s *Session) startDeliver() {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	for _, r := range s.recv {
		s.setDeliveryLocked(contract.Delivery{Node: r.Node(), State: contract.DeliveryConnecting})
		if s.first == "" {
			s.startRunLocked(r)
		}
	}
}

func (s *Session) startRunLocked(r contract.Receiver) {
	if s.pushClosed {
		return
	}
	run := &pushRun{r: r, sub: s.out.Subscribe(queue.Reliable, pushBuf, contract.KindText, contract.KindControl)}
	if s.runs == nil {
		s.runs = map[string]*pushRun{}
	}
	s.runs[r.Node()] = run
	s.pushWG.Add(1)
	go func() {
		defer s.pushWG.Done()
		s.pushTo(run)
	}()
}

// waitPush 在会话结束、本机推字全部收尾后关闭 pushEnd（Open 时起一个）。
func (s *Session) waitPush() {
	<-s.done
	s.pushMu.Lock()
	s.pushClosed = true
	s.pushMu.Unlock()
	s.pushWG.Wait()
	close(s.pushEnd)
}

// PushDone 在会话结束、本机推字全部收尾后关闭（每个收字方都确认收完、出错，或会话结束后过了 pushGrace）；
// 之后 Deliveries 是最终结果。交给别的机器调时，那台在调用结束时报的最后情况也已经记下了。
//
// 会话的 Done 不等推字：字已经出完了，收字方确认慢不该拖住会话本身。
func (s *Session) PushDone() <-chan struct{} { return s.pushEnd }

// pushGrace：会话结束后推字还能用多久（送完剩下的字、等收字方确认）。
const pushGrace = 10 * time.Second

// pushBuf：推字的缓冲（帧数）。文本小，收字方慢时宁可等也不丢。
const pushBuf = 512

func (s *Session) pushTo(run *pushRun) {
	defer run.sub.Close()
	r := run.r
	// 不用会话 ctx：会话一结束它就取消了，而最后几个字和收尾还在路上。会话结束后再给 pushGrace，
	// 收字方卡住也不会一直挂着。
	ctx, cancel := context.WithCancel(s.t.ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, func() { time.AfterFunc(pushGrace, cancel) })
	defer stop()
	p, err := r.Open(ctx)
	if err != nil {
		s.report(run, err)
		return
	}
	s.reportState(run, contract.DeliverySending, nil)
	var gone <-chan struct{} // 收字方先结束了这一路（拒收、被移出名单）
	w, _ := p.(contract.PushWatcher)
	if w != nil {
		gone = w.Done()
	}
	c := run.sub.C()
	for {
		select {
		case f, ok := <-c:
			if !ok {
				if err := run.sub.Err(); err != nil { // 推得太慢被踢（hub.ErrSlowConsumer）
					p.Close()
					s.report(run, err)
					return
				}
				// 会话结束，或说话中途被移出收字方：正常收尾，等收字方确认。
				s.reportState(run, contract.DeliveryDone, p.Close())
				return
			}
			// 错误由各自的会话报；送字情况是发起方的事，不推给收字方。
			if f.IsControl(contract.CtlError) || f.IsControl(contract.CtlDeliver) {
				continue
			}
			if err := p.Push(ctx, f); err != nil {
				p.Close()
				s.report(run, err)
				return
			}
		case <-gone:
			err := w.Err()
			p.Close()
			if err == nil {
				err = errors.New("engine: 收字方结束了这一路")
			}
			s.report(run, err)
			return
		}
	}
}

func (s *Session) report(run *pushRun, err error) {
	s.reportState(run, contract.DeliveryFailed, err)
}

// reportState 记下一路的情况：err 不为 nil 时一律记成没送到。这一路已经被换掉（同一收字方又加了一路）时不记。
func (s *Session) reportState(run *pushRun, st contract.DeliveryState, err error) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	n := run.r.Node()
	if cur, ok := s.runs[n]; ok && cur != run {
		return
	}
	d := contract.Delivery{Node: n, State: st}
	if err != nil {
		d.State, d.Error = contract.DeliveryFailed, err.Error()
	}
	s.setDeliveryLocked(d)
}

// setDeliveryLocked 记下一个收字方的情况，并作为 CtlDeliver 帧发给本机的订阅者（会话已结束时只记）。
// 不经 output.Put：它不是模型的输出，不能算首帧延迟。
func (s *Session) setDeliveryLocked(d contract.Delivery) {
	if s.deliv == nil {
		s.deliv = map[string]contract.Delivery{}
	}
	if old, ok := s.deliv[d.Node]; ok && old == d {
		return
	}
	s.deliv[d.Node] = d
	_ = s.out.Put(context.Background(), s.stamp(contract.DeliveryFrame(d)))
}

// noteRemote 记下调模型的那台报回来的一个收字方的情况（output.Put 里截下的 CtlDeliver）。
func (s *Session) noteRemote(d contract.Delivery) {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if s.deliv == nil {
		s.deliv = map[string]contract.Delivery{}
	}
	s.deliv[d.Node] = d
}

// Deliveries 返回每个收字方现在的情况（键是机器 ID）。本机推的由会话自己记；别的机器推的是它报回来的。
// 每次情况变化也作为 CtlDeliver 控制帧发给订阅者。最终结果在 PushDone 之后。
func (s *Session) Deliveries() map[string]contract.Delivery {
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	out := make(map[string]contract.Delivery, len(s.deliv))
	for k, v := range s.deliv {
		out[k] = v
	}
	return out
}

// SetDeliver 把这次会话的收字方换成 recv（说话中途在「送到」里开关），按机器 ID 比：新出现的开始推，不见了的停推，
// 已有的不动。不换由谁调：本机调时本机开、停对应的那一路；别的机器调时把整组新委托交给那台（contract.DeliverUpdater）。
// 那台不支持中途换时返回 contract.ErrUnsupported，新加的收字方记成没送到（下次开会话才生效），停推的那台照样会收到字。
// 会话结束后返回 ErrSessionEnded。
func (s *Session) SetDeliver(recv []contract.Receiver) error {
	select {
	case <-s.done:
		return ErrSessionEnded
	default:
	}
	seen := map[string]bool{}
	var uniq []contract.Receiver
	for _, r := range recv {
		if !seen[r.Node()] {
			seen[r.Node()] = true
			uniq = append(uniq, r)
		}
	}
	s.pushMu.Lock()
	if s.pushClosed {
		s.pushMu.Unlock()
		return ErrSessionEnded
	}
	had := map[string]bool{}
	for _, r := range s.recv {
		had[r.Node()] = true
	}
	var added []string
	for _, r := range uniq {
		if !had[r.Node()] {
			added = append(added, r.Node())
		}
	}
	started := s.started.Load()
	if s.first == "" {
		s.recv = uniq
		for n := range had {
			if seen[n] {
				continue
			}
			if run := s.runs[n]; run != nil {
				delete(s.runs, n)
				run.sub.Close() // 这一路读完已缓冲的字就正常收尾，收尾结果照样报（见 reportState）
			} else {
				s.setDeliveryLocked(contract.Delivery{Node: n, State: contract.DeliveryDone})
			}
		}
		for _, r := range uniq {
			if had[r.Node()] {
				continue
			}
			s.setDeliveryLocked(contract.Delivery{Node: r.Node(), State: contract.DeliveryConnecting})
			if started {
				s.startRunLocked(r)
			}
		}
		s.pushMu.Unlock()
		return nil
	}
	s.pushMu.Unlock()

	// 别的机器调：整组新委托交给它。生成不了委托的收字方直接记成没送到。
	var (
		ds   []contract.Delegation
		sent []contract.Receiver
	)
	bad := map[string]error{}
	for _, r := range uniq {
		d, err := r.Delegate(s.first)
		if err != nil {
			bad[r.Node()] = err
			continue
		}
		ds = append(ds, d)
		sent = append(sent, r)
	}
	var err error
	if up, ok := s.prep.(contract.DeliverUpdater); ok {
		err = up.UpdateDeliver(s.ctx, ds)
	} else {
		err = fmt.Errorf("%w：调模型的那台不支持中途换收字方", contract.ErrUnsupported)
	}
	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	if err == nil {
		// 那台换上了才算换了；老版本不认时这次会话照旧（那台手上还是原来那组），下次开始说话时生效。
		s.recv = uniq
		if s.rset != nil {
			s.rset.set(sent)
		}
	}
	for _, n := range added {
		switch {
		case bad[n] != nil:
			s.setDeliveryLocked(contract.Delivery{Node: n, State: contract.DeliveryFailed, Error: bad[n].Error()})
		case err != nil:
			s.setDeliveryLocked(contract.Delivery{Node: n, State: contract.DeliveryFailed, Error: err.Error() + "（下次开始说话时生效）"})
		default:
			s.setDeliveryLocked(contract.Delivery{Node: n, State: contract.DeliveryConnecting})
		}
	}
	return err
}

// remoteSet 是别的机器调时交给它推的那组收字方。中途换收字方成功后更新，续期（PrepareOptions.Renew）按它重新分委托，
// 那台按「同一组」验续期。
type remoteSet struct {
	mu   sync.Mutex
	recv []contract.Receiver
}

func (r *remoteSet) get() []contract.Receiver {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recv
}

func (r *remoteSet) set(v []contract.Receiver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recv = v
}

func receiverIDs(recv []contract.Receiver) []string {
	out := make([]string, 0, len(recv))
	for _, r := range recv {
		out = append(out, r.Node())
	}
	return slices.Clip(out)
}
