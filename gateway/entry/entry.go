// Package entry 组装内核对外的一整套入口（自家协议、兼容接口、可选的节点入口），外面套本机令牌和 Origin 检查。
//
// 内核命令行 cmd/vox 和桌面 App 都用它：两边以前各写一份，一边加了入口另一边容易漏。
package entry

import (
	"net/http"
	"strings"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/compatgw"
	"github.com/w23x0/Vox/gateway/httpgw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/gateway/wsgw"
)

// Route 是额外挂上的一个入口。
type Route struct {
	Method, Path string
	Handler      http.Handler
	// Public 表示不要本机令牌：节点入口、牵线入口的鉴权在节点协议里（凭证 + 机器身份证明）；
	// 本机字幕页的静态文件不含任何秘密。Path 以 "/" 结尾时整个前缀都不要令牌。
	Public bool
}

// Config 是一套入口的配置。
type Config struct {
	Engine *engine.Engine
	// DefaultTenant 是请求没带 X-Vox-Tenant 头时用的租户。
	DefaultTenant string
	// Token 是本机令牌（Authorization: Bearer / x-api-key）。
	Token string
	// Origins 是放行的浏览器 Origin；nil 用 gateway.DefaultOrigins。
	Origins []string
	RTC     rtcgw.Config
	Extra   []Route
}

// New 返回整套入口。/healthz 和 Extra 里标了 Public 的不要令牌，其余都要。
func New(c Config) (http.Handler, error) {
	origins := c.Origins
	if origins == nil {
		origins = gateway.DefaultOrigins
	}
	resolve := gateway.HeaderResolver(c.Engine, c.DefaultTenant)
	rtc, err := rtcgw.New(resolve, c.RTC)
	if err != nil {
		return nil, err
	}
	compat := compatgw.New(resolve, origins)
	mux := http.NewServeMux()
	mux.Handle("/", httpgw.New(resolve))
	for _, p := range compatgw.Paths {
		mux.Handle(p, compat)
	}
	mux.Handle("GET /v1/ws", wsgw.New(resolve, origins))
	mux.Handle("POST /v1/rtc/offer", rtc)

	public := map[string]bool{"/healthz": true}
	var publicPrefix []string
	for _, r := range c.Extra {
		pattern := r.Path
		if r.Method != "" {
			pattern = r.Method + " " + r.Path
		}
		mux.Handle(pattern, r.Handler)
		switch {
		case r.Public && strings.HasSuffix(r.Path, "/"):
			publicPrefix = append(publicPrefix, r.Path)
		case r.Public:
			public[r.Path] = true
		}
	}
	isPublic := func(r *http.Request) bool {
		if public[r.URL.Path] {
			return true
		}
		for _, p := range publicPrefix {
			if strings.HasPrefix(r.URL.Path, p) {
				return true
			}
		}
		return false
	}
	// Guard 套在整个 mux 外面（预检要先于按方法分发的路由应答），见 gateway.Guard。
	return gateway.Guard(mux, gateway.GuardConfig{
		Token:   c.Token,
		Origins: origins,
		Public:  isPublic,
		Deny: func(w http.ResponseWriter, r *http.Request, code int, msg string) {
			if compatgw.Owns(r.URL.Path) {
				compatgw.Deny(w, r, code, msg)
				return
			}
			gateway.DenyJSON(w, r, code, msg)
		},
	}), nil
}
