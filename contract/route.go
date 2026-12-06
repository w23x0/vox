package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Security 是一条调用路线的安全等级：除了模型厂商（它必然看到明文），还有谁能看到明文。
// 数值越大越安全，可以直接比较（min 即「整条路线里最弱的一段」）。
type Security uint8

const (
	SecurityUnknown Security = iota
	// SecurityOther：经别人的节点调，那个节点的主人能看到明文。
	SecurityOther
	// SecurityOwn：经自己的另一台机器调。
	SecurityOwn
	// SecurityDirect：本机直连厂商（或本机模型），除厂商外没有第三方。
	SecurityDirect
)

var securityNames = [...]string{SecurityUnknown: "unknown", SecurityOther: "other", SecurityOwn: "own", SecurityDirect: "direct"}

func (s Security) String() string {
	if int(s) < len(securityNames) {
		return securityNames[s]
	}
	return "unknown"
}

func (s Security) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s *Security) UnmarshalText(b []byte) error {
	v, ok := ParseSecurity(string(b))
	if !ok {
		return fmt.Errorf("contract: unknown security level %q (want direct / own / other)", b)
	}
	*s = v
	return nil
}

// ParseSecurity 是 String 的逆操作。空串解析成 SecurityUnknown。
func ParseSecurity(s string) (Security, bool) {
	if s == "" {
		return SecurityUnknown, true
	}
	for v, n := range securityNames {
		if n == s {
			return Security(v), true
		}
	}
	return SecurityUnknown, false
}

// Route 是一次调用实际走的路线。
type Route struct {
	// Node 是实际调模型的那台机器的身份（stream.Identity.ID()）；空 = 本机。
	// 经过多跳时是最后一跳，也就是真正连厂商的那台。
	Node string `json:"node,omitempty"`
	// Security 是整条路线的安全等级。
	Security Security `json:"security"`
}

// PrepareOptions 是 Prepare 的参数：除了输入输出，Call 里会话打开前就要知道的那部分。
type PrepareOptions struct {
	Mode   Mode
	Params json.RawMessage
	Thread string
	// Deliver 是要远端把这次调用的字直接推过去的收字方（见 Delegation）。不认的远端必须报错，不能悄悄只回给发起方。
	Deliver []Delegation
	// Renew 重新生成 Deliver（同一批收字方、新签的委托）。委托是短期的，比它长的会话要在过期前续上：
	// 模型在会话进行中按委托的到期时间自己调它，把新委托交给远端。没有收字方时为 nil。
	Renew func() ([]Delegation, error)
}

// Preparer 是 Model 的可选接口：在读调用方的任何输入之前，先把上游准备好（连上远端节点、
// 握手、远端开好会话）。准备失败时内核可以换一条路线，调用方毫无察觉；一旦开始 Run，
// 输入已经被读走，就没法换了。
//
// 只有「连接本身可能失败、而且失败得快」的模型才值得实现它（目前是 node driver）。
// 直连厂商的 driver 不实现：它们的失败多半在握手阶段由 Run 直接报出来。
type Preparer interface {
	Prepare(ctx context.Context, o PrepareOptions) (Prepared, error)
}

// Prepared 是准备好的一次调用。Run 最多调用一次，用的是准备好的连接（Call 里的 Mode/Params/Thread 被忽略）；
// 准备好之后决定不用了，必须调用 Close 释放连接。Run 返回后再调 Close 也是安全的。
type Prepared interface {
	Model
	Route() Route
	Close() error
}

// Timed 是 Prepared 的可选接口：真正调模型的那台（远端节点）报它自己量到的「收到第一帧输入 →
// 模型出第一个字」。内核拿它把一条线路的延迟拆成「到那台的网络」和「那台出第一个字」两段，
// 后者在「B 直接看 A 的字」里决定该由哪台来调。还没出字、或对方不报时 ok 为 false。
type Timed interface {
	FirstText() (d time.Duration, ok bool)
}

// Pinger 是 Model 的可选接口：量本机到这个模型所在机器的往返时间（不开会话、不调模型）。
// 只有经别的机器调的模型（node driver）实现；本机直连厂商的那一段不归内核量。
type Pinger interface {
	Ping(ctx context.Context) (rtt time.Duration, err error)
}

// Delegation 是「A 说的话到 B 看到的字」里，发起方 A 交给真正调模型那台（X）的一个收字方 B：
// X 拿着它自己连 B，把这次调用出的字直接推过去，不绕回 A。
//
// Token 是 A 从 B 签给 A 的送字凭证（RightDeliver）往下分出来的：只能送字、短期、绑定 X；
// Via 是 A 用自己的机器身份签的来源证明（允许 X 替 A 送），B 据此确认字是 A 的、A 确实托付了 X。
// X 就是 B 自己时（A 把声音交给 B、B 在本机调）不用连网，B 照样验这两样再显示。
//
// X 找 B 的办法和 A 一样：B 有直连地址就给 URL；B 在路由器后面、挂在常开节点上时给 Rendezvous 和 SignalToken，
// X 经那个常开节点牵线、点对点连 B。SignalToken 是 A 把自己的牵线凭证往下分成只能连 B、绑定 X、和委托一样短期的一张。
type Delegation struct {
	Node        string `json:"node"`                   // 收字方 B 的机器 ID
	URL         string `json:"url,omitempty"`          // B 的节点入口（直连地址）
	Rendezvous  string `json:"rendezvous,omitempty"`   // B 挂着的常开节点的牵线入口
	SignalToken string `json:"signal_token,omitempty"` // 在 Rendezvous 上只能连 B 的牵线凭证（绑定 X）
	Token       string `json:"token"`
	Via         []byte `json:"via"`
}

// Receiver 是一个收字方（B），由发起方 A 这边的配置提供（桌面 App 的借用名单、命令行参数）。
// 内核按整段延迟挑由谁来调（A 自己、中继、或 B 自己），再由那台把字推给 B：
//   - A 自己调时用 Open 直接推；
//   - 交给别的机器（中继 R、或 B 自己）调时，用 Delegate 生成一份委托交给它。
type Receiver interface {
	// Node 是 B 的机器 ID。
	Node() string
	// Open 从本机开一条到 B 的送字连接。
	Open(ctx context.Context) (Pusher, error)
	// Ping 量本机到 B 的往返时间（A 自己调时最后一段的网络）。
	Ping(ctx context.Context) (time.Duration, error)
	// Delegate 生成交给机器 x（机器 ID）的委托，x 替本机把字推给 B。
	Delegate(x string) (Delegation, error)
}

// Pusher 是一条到收字方的送字连接。
type Pusher interface {
	// Push 送一帧（文本、控制帧）。不可并发调用。
	Push(ctx context.Context, f Frame) error
	// Close 告诉对方送完了并等对方确认；返回对方报的错误（如被移出名单）。
	Close() error
}

// DeliverProber 是 Model 的可选接口（node driver）：量本机到模型所在那台的往返，同时请那台量它到每个收字方的往返
// （ds 是交给那台的委托）。发起方据此算「交给那台调」时整段多久。down 的键是收字方机器 ID，量不到的不列。
type DeliverProber interface {
	ProbeDeliver(ctx context.Context, ds []Delegation) (rtt time.Duration, down map[string]time.Duration, err error)
}

// LatencyHint 是 Model 的可选接口：模型所在那台自己报的「出第一个字」（它调这个模型时量的），
// 本机还没经它调过时拿来估整段延迟。没有时 ok 为 false。
type LatencyHint interface {
	FirstTextHint() (d time.Duration, ok bool)
}

// CtlDeliver（"deliver"）：内核 → 订阅者，一个收字方的送字情况变了（「A 说的话到 B 看到的字」），Data 是 JSON 的 Delivery。
// 调模型的那台是别的机器时，由它的会话发、经调用连接带回发起方的会话，所以发起方看到的总是每个收字方实际的情况，
// 不管字是本机推、中继推，还是收字方自己调。推字时不把它推给收字方（别的收字方的情况不归它知道）。
const CtlDeliver = "deliver"

// DeliveryState 是一个收字方的送字情况。
type DeliveryState string

const (
	// DeliveryConnecting：正在连收字方（还没握手完）。
	DeliveryConnecting DeliveryState = "connecting"
	// DeliverySending：连上了，字在往那边推。
	DeliverySending DeliveryState = "sending"
	// DeliveryDone：推完了（会话结束、收字方确认收完），或说话中途被移出收字方、正常断开。
	DeliveryDone DeliveryState = "done"
	// DeliveryFailed：没送到（连不上、被拒、中途断开），Error 是原因。
	DeliveryFailed DeliveryState = "failed"
)

// Delivery 是 CtlDeliver 的载荷：一个收字方现在的情况。
type Delivery struct {
	Node  string        `json:"node"` // 收字方的机器 ID
	State DeliveryState `json:"state"`
	Error string        `json:"error,omitempty"`
}

// DeliveryFrame 把一个收字方的情况做成 CtlDeliver 控制帧。
func DeliveryFrame(d Delivery) Frame {
	b, _ := json.Marshal(d)
	return Control(CtlDeliver, b)
}

// ParseDelivery 读 CtlDeliver 控制帧；不是这种帧或内容不对时 ok 为 false。
func ParseDelivery(f Frame) (d Delivery, ok bool) {
	if !f.IsControl(CtlDeliver) || json.Unmarshal(f.Data, &d) != nil || d.Node == "" {
		return Delivery{}, false
	}
	return d, true
}

// DeliverUpdater 是 Prepared 的可选接口：会话中途换收字方（说话中途在「送到」里开关），不换由谁调。
// ds 是整组新的收字方（交给那台的委托），那台按机器 ID 比：新出现的开始推，不见了的停推。
// 对方不支持（老版本）时返回 ErrUnsupported，这时只能下次开会话再生效。
type DeliverUpdater interface {
	UpdateDeliver(ctx context.Context, ds []Delegation) error
}

// PushWatcher 是 Pusher 的可选接口：收字方先结束了这一路（拒收、被移出名单、断开）时 Done 关闭，Err 是原因。
// 内核据此在没有字可推的时候也能立刻知道没送到，而不是等下一个字推不出去。
type PushWatcher interface {
	Done() <-chan struct{}
	Err() error
}
