package chatbox

import (
	"fmt"
	"strings"
)

// 最小 OSC 1.0 消息编码器：只编 VRChat 聊天框用得到的类型（字符串、布尔），不编 bundle。
//
// 一条消息 = 地址字符串 + 类型标签字符串（以 ',' 开头）+ 各参数。
// 字符串以 NUL 结尾，再补 NUL 到 4 字节对齐；布尔只在类型标签里写 'T' / 'F'，没有参数字节。
// 规范：https://opensoundcontrol.stanford.edu/spec-1_0.html

// encodeMessage 编一条 OSC 消息。args 只接受 string 和 bool；地址必须以 '/' 开头。
func encodeMessage(addr string, args ...any) ([]byte, error) {
	if !strings.HasPrefix(addr, "/") {
		return nil, fmt.Errorf("osc: address %q must start with '/'", addr)
	}
	tags := []byte{','}
	var data []byte
	for _, a := range args {
		switch v := a.(type) {
		case string:
			if strings.IndexByte(v, 0) >= 0 {
				return nil, fmt.Errorf("osc: string argument contains NUL")
			}
			tags = append(tags, 's')
			data = appendString(data, v)
		case bool:
			if v {
				tags = append(tags, 'T')
			} else {
				tags = append(tags, 'F')
			}
		default:
			return nil, fmt.Errorf("osc: unsupported argument type %T", a)
		}
	}
	b := appendString(nil, addr)
	b = appendString(b, string(tags))
	return append(b, data...), nil
}

// appendString 写一个 OSC 字符串：内容 + 至少一个 NUL，总长补到 4 的倍数。
func appendString(b []byte, s string) []byte {
	b = append(b, s...)
	pad := 4 - len(s)%4 // 1..4 个 NUL：恰好对齐时也要补满 4 个，保证有结尾 NUL
	for range pad {
		b = append(b, 0)
	}
	return b
}
