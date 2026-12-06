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
	// Deliver 非空时请调模型的那台把输出直接写进一条流（「B 直接看 A 的字」）。做不到的 Preparer 必须报错，
	// 不能悄悄照常调：那样听的人收不到字，发起方却以为送到了。
	Deliver *Delivery
}

// MsgConn 是一条有序、可靠、按消息分界的双向通道（和 stream.Conn 的方法一样；定义在这里是为了
// contract 不依赖 stream）。
type MsgConn interface {
	Send(ctx context.Context, msg []byte) error
	Recv(ctx context.Context) ([]byte, error)
	Close() error
}

// Delivery 是「把字直接写进发起方的字幕流」需要的东西，由流的所有者（发起方内核里的 stream.Publication）提供，
// 见 node.Delivery。调模型的那台拿 Token 往流里写；流托管在那台上，所有者经 Attach 连过去，
// 负责验听的人的身份、把密钥包给他们、撤销。
type Delivery struct {
	Stream string // 流地址
	Sealed bool
	// Token 给调模型的那台（机器 ID）签一张绑定它的凭证：能往流里发，加密流还能订阅（好拿密钥）。
	Token func(node string) (string, error)
	// Attach 让所有者链路连到 node（机器 ID）那台的流入口（dial 连过去），返回这次调用用完时调的 release。
	// 链路在调用之间留着：那台上的流跟着它常驻，听的人一直连着，撤销照常生效；没人用一段时间后才断开。
	// 同一条流已经连着那台时不再 dial。
	Attach func(ctx context.Context, node string, dial func(context.Context) (MsgConn, error)) (release func(), err error)
	// Listeners 是这条流现在的听众（机器 ID）。非 nil 时选路只算这些人报来的往返：中继记下的是所有
	// 拿着发起方往下分的「只能量」凭证来量它的机器，其中可能有已撤销的、或别的流的听众。nil = 都算。
	Listeners []string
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

// Prober 是 Pinger 的加强版：除了往返时间，还带回那台顺带报的东西（「B 直接看 A 的字」选路用）。
type Prober interface {
	Probe(ctx context.Context) (ProbeReport, error)
}

// ProbeReport 是量一次的结果。
type ProbeReport struct {
	RTT time.Duration
	// Relay：那台能把字直接送到流上（Delivery）。
	Relay bool
	// Listeners：听的人到那台的往返（那台量的），键是听的人的机器 ID。
	Listeners map[string]time.Duration
	// Model / ModelSamples：那台自己调这个模型出第一个字的表现；它没调过时 ModelSamples 为 0。
	Model        time.Duration
	ModelSamples int
}

// ProbeDelegator 是经别的机器调的模型（node driver）的可选接口：从调那台的凭证往下分一张
// 「只能量到那台、绑定 holder 这台机器」的凭证，给听的人定期量那台用（「B 直接看 A 的字」）。
// url 是那台的节点调用入口，听的人由它找到流入口。那台不能代送（比如经常开节点牵线、没有直连地址）时
// 返回 ErrNoDelivery。
type ProbeDelegator interface {
	DelegateProbe(holder string, notAfter time.Time) (url, token string, err error)
}

// Pinger 是 Model 的可选接口：量本机到这个模型所在机器的往返时间（不开会话、不调模型）。
// 只有经别的机器调的模型（node driver）实现；本机直连厂商的那一段不归内核量。
type Pinger interface {
	Ping(ctx context.Context) (rtt time.Duration, err error)
}
