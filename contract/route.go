package contract

import "fmt"

// Security 是一条调用路线的安全等级：除了模型厂商（它必然看到明文），还有谁能看到明文。
// 旧的「经别的电脑调模型」删除后，路线只剩本机直连（SecurityDirect）；这个类型暂时留着，
// 因为 app/pipeline 的路线显示还在用它，等那边清理后一并删。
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
