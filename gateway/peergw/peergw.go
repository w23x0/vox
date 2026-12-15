// Package peergw 是两个互相允许的节点之间「起点说话、终点看字」（node 协议的 talk）。
//
// 起点 B 凭终点 A 签的 publish 凭证连到 A（直连 A 的 /v1/node，或经常开节点牵线后点对点；
// A 这边的入口复用 nodegw.Server，见 nodegw.Server.Talk）。会话开始时按实测延迟选一次走法，中途不换：
//
//	self（起点调）  B 本机调模型，把字幕帧发给 A
//	peer（终点调）  B 把语音发给 A，A 调模型，结果留在 A 本机（B 要的话顺带发一份文字回去）
//
// 起点本机已经在调模型（流水线还开着本机要用结果的输出）时用 SpeakOptions.Relay：固定起点调、
// 只把那边的字幕转过去，同一句话不调两次模型、不付两份钱。
//
// 终点调时用谁的额度：起点付费。B 用长期密钥签短期令牌（contract.TokenIssuer），经连接交给 A；
// A 每次（重）连厂商前向 B 要一张新的，不做续期。厂商不支持令牌、或 B 没有模型时，只有 A 明确允许
// 用自己的某个模型替这个人调（Policy.Own）才用 A 的密钥，否则终点调不可用。长期密钥不离开本机。
//
// 为什么要选：模型结果回到调它的那台机器。让离服务商近的一方调，可以少绕一段远路（例：A 在日本、B 在美国、
// 服务商在新加坡，B 说话时把语音交给 A 调，结果直接留在 A，不走「美→新→美→日」）。
//
// 选法：优先使用同路线的端到端样本。否则分别计入传字幕或传语音的耗时，没有单向数据时
// 用两机 ping 最小往返的一半估算。模型没有出字样本时，仅用连接就绪时间作粗略估计，
// 不冒充实测出字时间。没有新鲜的就绪数据时才探测（见 MeasureMaxAge）。
// 选的结果和依据（Decision）两边都拿得到：B 在 Speaker.Decision，A 在 Talk.Decision。
//
// 线上：hello 的 params 是 Hello，welcome 的 talk 是 Offer，之后的控制消息是 msg：
//
//	B → A  ping{n}                 A → B  pong{n}
//	B → A  probe{key, token}       A → B  probed{latency | error}    只在 A 手上没有新数据时
//	B → A  start{decision}
//	self：  B → A 字幕帧……；B → A done{error, usage}
//	peer：  A → B token_request    B → A token{token | error}        仅 key = token，每次连厂商前
//	        A → B ready{audio_in}（每次连上厂商）；B → A 语音帧……，end
//	        A → B 文字帧（Hello.Text 时）；A → B done{error, usage}
//
// 属于自家协议，版本见 node.ProtoVersion。
// 多方协商、按权限代译和仅中继字幕由 gateway/captiongw 负责，两者共用 routing 选路。
package peergw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

// 走法。
const (
	RouteSelf = "self" // 起点调：起点本机调，把字幕发过去
	RoutePeer = "peer" // 终点调
)

// 终点调时用谁的密钥。
const (
	KeyToken = "token" // 起点签的短期令牌（起点付费）
	KeyOwn   = "own"   // 终点自己的模型（终点出钱，须终点明确允许）
)

// MeasureMaxAge：到服务商的延迟数据超过这么久没更新就重新探测（线路基本不变，低频测）。
var MeasureMaxAge = 6 * time.Hour

// ProbeTimeout 是一次探测等模型就绪的上限。
var ProbeTimeout = 15 * time.Second

// retryBackoff：终点调时厂商断开，等这么久再重连（测试里改短）。
var retryBackoff = time.Second

const (
	pings            = 3
	negotiateTimeout = 45 * time.Second // 握手之后到 start：含两边各一次探测
	tokenTimeout     = 15 * time.Second // 向起点要令牌
	maxQuickRetries  = 3                // 终点调时连续这么多次「连上没多久就断」就放弃
	quickRun         = 30 * time.Second // 连上不到这么久就断算一次「很快断」
)

var (
	// ErrNoRoute：两条走法都走不了（起点没有模型，终点又不允许替他调）。
	ErrNoRoute = errors.New("peergw: 没有能用的走法")
	// ErrProtocol：对方发来的消息不合协议。
	ErrProtocol = errors.New("peergw: 对方发来的消息不合协议")
)

// Hello 是起点在握手里报的情况（node hello 的 params）。
type Hello struct {
	// Model：起点本机有模型，能起点调。
	Model bool `json:"model"`
	// Upstream / Driver：起点模型的上游（模型目录里的 provider/id）和 driver；终点据此查自己到这个上游的延迟、
	// 判断能不能用起点的令牌打开。
	Upstream string `json:"upstream,omitempty"`
	Driver   string `json:"driver,omitempty"`
	// Token：起点的模型能签短期令牌。
	Token bool `json:"token,omitempty"`
	// Source 是起点说的语种（source_language）；空 = 让模型自动识别。
	Source string `json:"source_language,omitempty"`
	// Text：终点调时，要一份文字发回起点。
	Text bool `json:"text,omitempty"`
}

// Offer 是终点在 welcome 里的回答。
type Offer struct {
	// Target 是终点要的语种（target_language）：两条走法都译成它。空 = 模型默认。
	Target string `json:"target_language,omitempty"`
	// Token：终点允许、也能用起点的令牌替他调（driver 编进来了）。
	Token bool `json:"token,omitempty"`
	// TokenLatency 是终点到起点那个上游的延迟；0 = 没有新数据（要的话发 probe）。
	TokenLatency time.Duration `json:"token_latency,omitempty"`
	// Own：终点允许用自己的模型替起点调（终点出钱）。
	Own bool `json:"own,omitempty"`
	// OwnLatency 是终点到自己那个模型上游的延迟；0 = 没有新数据。
	OwnLatency time.Duration `json:"own_latency,omitempty"`
}

// Decision 是一次会话选的走法和依据。时长为 0 表示测不到 / 这条走法不可用。
type Decision struct {
	Route string `json:"route"`         // RouteSelf / RoutePeer
	Key   string `json:"key,omitempty"` // peer 时用谁的密钥：KeyToken / KeyOwn
	// Self 是起点到服务商，Peer 是终点到服务商，RTT 是两台机器之间的往返。
	Self   time.Duration `json:"self,omitempty"`
	Peer   time.Duration `json:"peer,omitempty"`
	RTT    time.Duration `json:"rtt,omitempty"`
	Reason string        `json:"reason"`
}

func (d Decision) String() string {
	s := d.Route
	if d.Key != "" {
		s += "/" + d.Key
	}
	return fmt.Sprintf("%s（%s；起点→服务商 %s，两机往返 %s，终点→服务商 %s）", s, d.Reason, ms(d.Self), ms(d.RTT), ms(d.Peer))
}

func ms(d time.Duration) string {
	switch {
	case d <= 0:
		return "未知"
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	}
	return d.Round(time.Millisecond).String()
}

// choice 是选走法的输入。
type choice struct {
	selfOK  bool   // 能起点调
	selfWhy string // 不能起点调的原因
	peerKey string // 终点调用谁的密钥；空 = 终点调不可用
	peerWhy string // 终点调不可用的原因
	self    time.Duration
	peer    time.Duration
	rtt     time.Duration
	force   string // 调试：指定走法
	latency Latency
}

// Latency 可选地给出各方向的单向耗时和历史出字样本（由调用方保证时效）。
// Self、Peer 都从原声产生算到接收方收到译文。没有数据用零值。
// 接收方只在本机展示时没有额外的文字传输。
type Latency struct {
	Voice, Captions routing.Delay
	Self, Peer      routing.Timing
}

func decide(c choice) (Decision, error) {
	d := Decision{Self: c.self, Peer: c.peer, RTT: c.rtt}
	if c.force != "" && c.force != RouteSelf && c.force != RoutePeer {
		return d, fmt.Errorf("peergw: 不认识的走法 %q（self / peer）", c.force)
	}
	// 一次 talk 只承载一个方向和一个目标语种，两条候选共享这份输入。
	src := routing.Source{Session: "talk", Origin: "speaker", Track: "input"}
	voice := routing.Info{Kind: routing.Voice}
	demand := routing.Demand{Source: src, Receiver: "viewer", Want: routing.Info{Kind: routing.Captions, Language: "target"}}
	input := routing.Original(src, voice)
	hop := func(k routing.Content, delay routing.Delay) routing.Hop {
		if delay == (routing.Delay{}) && c.rtt > 0 {
			delay = routing.Delay{Duration: c.rtt / 2, Basis: routing.Estimated}
		}
		return routing.Hop{ID: "talk", From: src.Origin, To: demand.Receiver, Supports: k, Allowed: k, Delay: delay}
	}
	estimate := func(ready time.Duration) routing.Timing {
		if ready <= 0 {
			return routing.Timing{}
		}
		return routing.Timing{First: routing.Delay{Duration: ready, Basis: routing.Estimated}}
	}
	payment := routing.Own
	if c.peerKey == KeyToken {
		payment = routing.Delegated
	}
	self := routing.Model{At: src.Origin, Name: RouteSelf, Input: voice, Output: demand.Want, Payment: routing.Own,
		Available: c.selfOK, Authorized: c.force != RoutePeer, Elapsed: estimate(c.self)}
	peer := routing.Model{At: demand.Receiver, Name: RoutePeer, Input: voice, Output: demand.Want, Payment: payment,
		Available: c.peerKey != "", Authorized: c.force != RouteSelf, Elapsed: estimate(c.peer)}
	paths := []routing.Path{
		{Input: input, Steps: []routing.Step{self, hop(routing.Captions, c.latency.Captions)}},
		{Input: input, Steps: []routing.Step{hop(routing.Voice, c.latency.Voice), peer}},
	}
	names := []string{RouteSelf, RoutePeer}
	plan, err := routing.Choose(demand, paths, routing.Samples{paths[0].ID(): c.latency.Self, paths[1].ID(): c.latency.Peer})
	for i, why := range []string{c.selfWhy, c.peerWhy} {
		if why != "" && plan.Paths[i].Excluded != "" {
			plan.Paths[i].Excluded = why
		}
	}
	if err != nil {
		return d, fmt.Errorf("%w：起点调 %s，终点调 %s", ErrNoRoute, plan.Paths[0].Excluded, plan.Paths[1].Excluded)
	}
	d.Route, d.Reason = names[plan.Index], plan.Reason
	if d.Route == RoutePeer {
		d.Key = c.peerKey
	}
	if other := plan.Paths[1-plan.Index]; other.Excluded != "" {
		d.Reason += "，排除 " + names[1-plan.Index] + "（" + other.Excluded + "）"
	} else {
		d.Reason += fmt.Sprintf("，%s 首条 %s，定稿 %s", names[1-plan.Index], other.Timing.First, other.Timing.Final)
	}
	if c.force != "" {
		d.Reason = "指定 " + d.Reason
	}
	if c.self > 0 || c.peer > 0 {
		d.Reason += "（缺出字样本时按模型就绪时间粗估）"
	}
	return d, nil
}

// fresh 返回还新的延迟数据；没有、太旧、最近一次是失败时返回 0。
func fresh(st engine.CandidateStats, now time.Time) time.Duration {
	if st.Samples == 0 || st.Failures > 0 || now.Sub(st.LastUsed) > MeasureMaxAge {
		return 0
	}
	return st.Latency
}

// probe 开一个会话等模型就绪就关，返回之后这个上游的延迟估计（engine 在会话结束时已按同一口径记进统计）。
// 不说话、不出字：实时模型的厂商一般只按音频 / 字数计费，连上不说话不花钱（以厂商规则为准）。
func probe(ctx context.Context, ten *engine.Tenant, upstream string, open func(context.Context) (*engine.Session, error)) (time.Duration, error) {
	if upstream == "" {
		return 0, errors.New("peergw: 模型没声明上游，测不了")
	}
	pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	s, err := open(pctx)
	if err != nil {
		return 0, err
	}
	sub := s.Subscribe(queue.Reliable, 16, contract.KindControl)
	s.Start()
	ready := false
wait:
	for {
		select {
		case f, ok := <-sub.C():
			if !ok {
				break wait
			}
			if f.IsControl(contract.CtlReady) {
				ready = true
				break wait
			}
		case <-pctx.Done():
			break wait
		}
	}
	s.Cancel()
	<-s.Done()
	if !ready {
		if err := s.Err(); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return 0, err
		}
		return 0, errors.New("peergw: 探测时模型没有就绪（超时，或模型不报就绪）")
	}
	st := ten.UpstreamLatency(upstream)
	if st.Samples == 0 {
		return 0, errors.New("peergw: 探测后没有延迟数据")
	}
	return st.Latency, nil
}

// msg 是 talk 的控制消息，T 决定哪些字段有意义（见包注释）。
type msg struct {
	T        string                `json:"t"`
	N        int                   `json:"n,omitempty"`
	Key      string                `json:"key,omitempty"`
	Token    *contract.ShortToken  `json:"token,omitempty"`
	Latency  time.Duration         `json:"latency,omitempty"`
	Error    string                `json:"error,omitempty"`
	Decision *Decision             `json:"decision,omitempty"`
	AudioIn  *contract.AudioFormat `json:"audio_in,omitempty"`
}

const (
	tPing         = "ping"
	tPong         = "pong"
	tProbe        = "probe"
	tProbed       = "probed"
	tStart        = "start"
	tTokenRequest = "token_request"
	tToken        = "token"
	tReady        = "ready"
)

// strict 解析对方发来的 JSON：认不出的字段直接报错（不支持的不悄悄忽略）。
func strict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w：%v", ErrProtocol, err)
	}
	return nil
}

// callParams 是两条走法调模型的参数：译成终点要的语种，源语种按起点报的。
func callParams(target, source string) json.RawMessage {
	m := map[string]string{}
	if target != "" {
		m["target_language"] = target
	}
	if source != "" {
		m["source_language"] = source
	}
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m)
	return b
}

// sumUsage 累加用量；都没有时返回 nil。
func sumUsage(acc *contract.Usage, s *engine.Session) *contract.Usage {
	u, ok := s.Usage()
	if !ok {
		return acc
	}
	if acc == nil {
		return &u
	}
	v := acc.Add(u)
	return &v
}
