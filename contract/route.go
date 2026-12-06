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
