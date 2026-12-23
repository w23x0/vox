package exchange

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// Address 是一个服务的地址，写成一串方便转发：wss://主机/v1/node#服务的设备ID。
// 编号用来确认连到的就是它，不是冒充的。
type Address struct {
	URL    string // 不含编号，直接用来连
	Server string
}

// ParseAddress 只收加密连接，ws:// 只准本机回环。地址里不能带凭据。
func ParseAddress(s string) (Address, error) {
	raw, server, _ := strings.Cut(strings.TrimSpace(s), "#")
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.Scheme != "wss" && !(u.Scheme == "ws" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())) {
		return Address{}, errors.New("服务地址应为 wss://主机/v1/node#编号，ws:// 只用于本机")
	}
	if !machine(server) {
		return Address{}, errors.New("服务地址缺少 # 后面的编号，或编号不完整")
	}
	return Address{raw, server}, nil
}

func (a Address) String() string { return a.URL + "#" + a.Server }
