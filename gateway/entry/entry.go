// Package entry 组装内核对外的一整套入口（自家协议、兼容接口、可选的节点入口），外面套本机令牌和 Origin 检查。
//
// 内核命令行 cmd/vox 和桌面 App 都用它：两边以前各写一份，一边加了入口另一边容易漏。
package entry

import (
	"net/http"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/compatgw"
	"github.com/w23x0/Vox/gateway/httpgw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/gateway/wsgw"
	"github.com/w23x0/Vox/node"
)

// Route 是额外挂上的一个入口。
type Route struct {
	Method, Path string
	Handler      http.Handler
	// Public 表示不要本机令牌：节点入口、牵线入口的鉴权在节点协议里（凭证 + 机器身份证明）。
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
	// Captions 是本机名下的字幕流（/v1/captions，开会话的 deliver）；nil = 没有机器身份，这些接口回 503。
	Captions *node.Captions
	Extra    []Route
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
	var deliver gateway.Deliverer
	if c.Captions != nil {
		deliver = c.Captions
	}
	mux.Handle("/", httpgw.New(resolve, httpgw.Options{Captions: c.Captions}))
	for _, p := range compatgw.Paths {
		mux.Handle(p, compat)
	}
	mux.Handle("GET /v1/ws", wsgw.New(resolve, origins, deliver))
	mux.Handle("POST /v1/rtc/offer", rtc)

	public := map[string]bool{"/healthz": true}
	for _, r := range c.Extra {
		mux.Handle(r.Method+" "+r.Path, r.Handler)
		if r.Public {
			public[r.Path] = true
		}
	}
	// Guard 套在整个 mux 外面（预检要先于按方法分发的路由应答），见 gateway.Guard。
	return gateway.Guard(mux, gateway.GuardConfig{
		Token:   c.Token,
		Origins: origins,
		Public:  func(r *http.Request) bool { return public[r.URL.Path] },
		Deny: func(w http.ResponseWriter, r *http.Request, code int, msg string) {
			if compatgw.Owns(r.URL.Path) {
				compatgw.Deny(w, r, code, msg)
				return
			}
			gateway.DenyJSON(w, r, code, msg)
		},
	}), nil
}
