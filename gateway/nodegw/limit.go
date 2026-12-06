package nodegw

// 防滥用的上限（ROADMAP「自家服务器防滥用」：这一期只做内核侧的凭证鉴权、限频、限连接数）。
//
// 要防的主要是「A 说的话到 B 看到的字」里的中继：A 的委托能让本机替它去连任意地址（每次调用最多
// node.MaxDeliver 个收字方，量往返时也一样），不限的话一台被放行的调用方就能拿本机去反复连别的机器。
// 所以按调用方（出示凭证的那台机器）限三样：同时开着的连接、同时替它连着的收字方、新起「替它去连」的速度；
// 再限本机同时替所有人连着的收字方总数。
//
// 不放进 Admit：Admit 是「能不能用」（名单、撤销），Recheck 每次都会对进行中的调用再问一遍；
// 计数和令牌只该在开始时扣一次、结束时还。

import (
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/node"
)

// Limits 是节点入口的上限。零值字段表示那一项不限。
type Limits struct {
	// Calls：每台调用方同时最多几条连接（调用、量往返、推字、查询都算）。
	Calls int
	// Outbound：每台调用方同时最多让本机替它连几个收字方（替它推字、替它量到收字方的往返）。
	Outbound int
	// OutboundTotal：本机同时最多替所有调用方连几个收字方。
	OutboundTotal int
	// OutboundRate、OutboundBurst：每台调用方新起「替它去连收字方」的令牌桶，每秒补 OutboundRate 个，最多攒 OutboundBurst 个。
	// 一次带 n 个收字方的调用或量往返扣 n 个。OutboundRate 为 0 时不限速度。
	OutboundRate  float64
	OutboundBurst int
}

// DefaultLimits 是 cmd/vox 和桌面 App 的节点入口用的上限。正常用法离它很远：一次说话最多 16 个收字方；
// A 开会话时后台量往返，每条路线一分钟最多一次；续期不扣。
var DefaultLimits = Limits{
	Calls:         64,
	Outbound:      32,
	OutboundTotal: 256,
	OutboundRate:  0.5, // 每分钟 30 个
	OutboundBurst: 32,
}

// Limiter 按 Limits 计数。Server.Limiter 为 nil 时不限。可并发使用。
type Limiter struct {
	l   Limits
	now func() time.Time

	mu    sync.Mutex
	out   int // 本机替所有人连着的收字方
	peers map[string]*peerUse
}

type peerUse struct {
	calls  int
	out    int
	tokens float64
	at     time.Time // tokens 上次补的时间
}

// NewLimiter 按 l 建一个计数器。
func NewLimiter(l Limits) *Limiter {
	return &Limiter{l: l, now: time.Now, peers: map[string]*peerUse{}}
}

// begin 是调用方 caller 开一条连接，这条连接要本机替它连 outbound 个收字方。超限时返回 node.ErrBusy
// （对方会换路：A 的内核把这条候选记一次失败，改由本机或别的机器调）。成功时返回的 release 在连接结束时调一次。
func (l *Limiter) begin(caller string, outbound int) (release func(), err error) {
	return l.take(caller, outbound, true)
}

// extra 是调用进行中又要本机替调用方连 outbound 个收字方（说话中途在「送到」里加的）：只算收字方的个数和速度，
// 不算一条新连接。
func (l *Limiter) extra(caller string, outbound int) (release func(), err error) {
	return l.take(caller, outbound, false)
}

func (l *Limiter) take(caller string, outbound int, call bool) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	p := l.peers[caller]
	if p == nil {
		p = &peerUse{tokens: float64(l.l.OutboundBurst), at: now}
		l.peers[caller] = p
	}
	l.refill(p, now)
	switch {
	case call && l.l.Calls > 0 && p.calls >= l.l.Calls:
		err = fmt.Errorf("%w：这台机器同时开着的连接到上限（%d）", node.ErrBusy, l.l.Calls)
	case outbound > 0 && l.l.Outbound > 0 && p.out+outbound > l.l.Outbound:
		err = fmt.Errorf("%w：替这台机器连着的收字方到上限（%d）", node.ErrBusy, l.l.Outbound)
	case outbound > 0 && l.l.OutboundTotal > 0 && l.out+outbound > l.l.OutboundTotal:
		err = fmt.Errorf("%w：本机替别人连着的收字方到上限（%d）", node.ErrBusy, l.l.OutboundTotal)
	case outbound > 0 && l.l.OutboundRate > 0 && p.tokens < float64(outbound):
		err = fmt.Errorf("%w：这台机器让本机去连收字方太频繁，稍后再试", node.ErrBusy)
	}
	if err != nil {
		l.forget(caller, p)
		return nil, err
	}
	if call {
		p.calls++
	}
	p.out += outbound
	l.out += outbound
	if l.l.OutboundRate > 0 {
		p.tokens -= float64(outbound)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if call {
				p.calls--
			}
			p.out -= outbound
			l.out -= outbound
			l.refill(p, l.now())
			l.forget(caller, p)
		})
	}, nil
}

func (l *Limiter) refill(p *peerUse, now time.Time) {
	if l.l.OutboundRate <= 0 {
		return
	}
	if dt := now.Sub(p.at).Seconds(); dt > 0 {
		p.tokens = min(p.tokens+dt*l.l.OutboundRate, float64(l.l.OutboundBurst))
	}
	p.at = now
}

// forget 删掉闲着、令牌也满了的调用方，表不会随着见过的机器越来越大。令牌没满的留着，不然断开重连就能把桶刷满。
func (l *Limiter) forget(caller string, p *peerUse) {
	if p.calls == 0 && p.out == 0 && (l.l.OutboundRate <= 0 || p.tokens >= float64(l.l.OutboundBurst)) {
		delete(l.peers, caller)
	}
}
