package gateway

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// 本机网关鉴权：一枚令牌 + Origin 白名单。
//
// 令牌挡的是"本机上别的程序/网页顺手调用 Vox、花用户的模型额度"；
// Origin 白名单挡的是浏览器里的任意网页——浏览器会自动带上 Origin，网页伪造不了，
// 而非浏览器客户端不带 Origin，只看令牌。
//
// 令牌目前是整个本机实例一枚，不区分租户（租户仍由 Resolver 按 X-Vox-Tenant 选）。
// 多租户各自的令牌等部署成服务器上的节点时再说。

// DefaultOrigins 是默认放行的浏览器来源：Vencord 插件跑在 Discord 网页（及其测试通道）里。
var DefaultOrigins = []string{
	"https://discord.com",
	"https://ptb.discord.com",
	"https://canary.discord.com",
}

// DefaultTokenPath 返回令牌文件的默认位置：$XDG_CONFIG_HOME/vox/token，缺省 ~/.config/vox/token。
func DefaultTokenPath() (string, error) {
	dir, err := os.UserConfigDir() // Linux 上就是 $XDG_CONFIG_HOME，缺省 ~/.config
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "token"), nil
}

// LoadOrCreateToken 读取令牌文件；不存在就生成一枚新的写进去（目录 0700，文件 0600）。
//
// 文件对其他用户可读时拒绝启动（和 ssh 对私钥的态度一样）：令牌泄露给同机其他用户就等于没设。
func LoadOrCreateToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createToken(path)
	}
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("gateway: token file %s is accessible by other users (mode %04o); run chmod 600 on it", path, st.Mode().Perm())
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("gateway: token file %s is empty; delete it to generate a new one", path)
	}
	return tok, nil
}

func createToken(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	// O_EXCL：两个实例同时首次启动时只有一个能建成，另一个失败退出，
	// 而不是各写各的、让先启动的那个手里的令牌作废。
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(tok + "\n"); err != nil {
		f.Close()
		return "", err
	}
	return tok, f.Close()
}

// DenyFunc 写出一个拒绝响应。不同入口的错误格式不同（OpenAI 路由要用 OpenAI 的格式），
// 所以由挂载方决定怎么写。
type DenyFunc func(w http.ResponseWriter, r *http.Request, code int, msg string)

// GuardConfig 配置 Guard。
type GuardConfig struct {
	Token   string
	Origins []string                 // 精确匹配（scheme://host[:port]），不支持通配
	Public  func(*http.Request) bool // 不要令牌的请求（如 /healthz）；Origin 照样检查
	Deny    DenyFunc                 // nil 时用 DenyJSON
}

// DenyJSON 回 {"error": msg}，和 httpgw 的错误格式一致。
func DenyJSON(w http.ResponseWriter, _ *http.Request, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(map[string]string{"error": msg})
	w.Write(append(b, '\n'))
}

// Guard 给整个 mux 套上鉴权。要套在路由之外：OPTIONS 预检得先于按方法分发的路由被应答，
// 否则 "POST /v1/…" 这样的路由会对预检回 405。
func Guard(next http.Handler, cfg GuardConfig) http.Handler {
	allowed := make(map[string]bool, len(cfg.Origins))
	for _, o := range cfg.Origins {
		allowed[NormalizeOrigin(o)] = true
	}
	token := []byte(cfg.Token)
	deny := cfg.Deny
	if deny == nil {
		deny = DenyJSON
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			if !allowed[NormalizeOrigin(origin)] && !loopbackSameOrigin(r, origin) {
				deny(w, r, http.StatusForbidden, "origin not allowed")
				return
			}
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			// 让网页读得到自家协议的版本和会话 ID（默认只暴露几个简单响应头）。
			h.Set("Access-Control-Expose-Headers", "X-Vox-Protocol, X-Vox-Session")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				// 预检不带令牌（浏览器规定预检不发 Authorization），所以在令牌检查之前应答。
				h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				// 来源已经过白名单、真正的请求还要验令牌，所以预检时浏览器要带什么头就放什么头：
				// OpenAI / Anthropic 的 JS SDK 会带 x-api-key、anthropic-version、x-stainless-* 等一串头，
				// 写死清单总会漏。浏览器没说要带什么头时给一份基本清单。
				if req := r.Header.Get("Access-Control-Request-Headers"); req != "" {
					h.Set("Access-Control-Allow-Headers", req)
					h.Add("Vary", "Access-Control-Request-Headers")
				} else {
					h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Api-Key, X-Vox-Protocol, X-Vox-Tenant")
				}
				h.Set("Access-Control-Max-Age", "600")
				// Chromium（Discord 桌面版即是）从公网页面访问 127.0.0.1 时会额外要求这个头，
				// 否则预检通过了请求也发不出去。
				if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
					h.Set("Access-Control-Allow-Private-Network", "true")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if cfg.Public != nil && cfg.Public(r) {
			next.ServeHTTP(w, r)
			return
		}
		if !tokenOK(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="vox"`)
			deny(w, r, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenOK 检查请求里的令牌。Anthropic SDK 默认把 API Key 放在 x-api-key 头里，所以也认它。
// WebSocket 浏览器 API 设不了自定义头，所以 /v1/ws 和插件接口（/v1/plugin/…）另外接受 ?token=，
// /v1/realtime 和 /v1/realtime/translations 另外接受 OpenAI 的子协议写法（见 realtimeProtocolToken）。
func tokenOK(r *http.Request, want []byte) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok && r.Header.Get("X-Api-Key") != "" {
		got, ok = r.Header.Get("X-Api-Key"), true
	}
	if !ok && (r.URL.Path == "/v1/ws" || strings.HasPrefix(r.URL.Path, PluginPathPrefix)) {
		got, ok = r.URL.Query().Get("token"), true
	}
	if !ok && (r.URL.Path == "/v1/realtime" || r.URL.Path == "/v1/realtime/translations") {
		got, ok = realtimeProtocolToken(r)
	}
	// 常量时间比较：逐字节比较的耗时差异会泄露"前几位猜对了"。
	// 长度不等时 ConstantTimeCompare 立即返回 0，这只泄露长度，而令牌长度本来就不是秘密。
	return ok && len(want) > 0 && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), want) == 1
}

// RealtimeKeyProtocol 是 OpenAI Realtime 在浏览器里传 API Key 的子协议前缀：
// openai-node 的 OpenAIRealtimeWebSocket 在浏览器里用 new WebSocket(url, ["realtime", "openai-insecure-api-key.<key>"]) 连。
// 走子协议而不是 URL 参数，令牌不会出现在访问日志和浏览器历史里；服务端只回选 "realtime"，不回显令牌。
const RealtimeKeyProtocol = "openai-insecure-api-key."

func realtimeProtocolToken(r *http.Request) (string, bool) {
	for _, h := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(h, ",") {
			if tok, ok := strings.CutPrefix(strings.TrimSpace(p), RealtimeKeyProtocol); ok {
				return tok, true
			}
		}
	}
	return "", false
}

// PluginPathPrefix 是桌面外壳的插件接口（app/pluginapi）的路径前缀。寄生在浏览器里的插件（OBS 浏览器源、
// 本机字幕页）只能用 WebSocket 的 URL 带令牌，所以这些路径也接受 ?token=。
const PluginPathPrefix = "/v1/plugin/"

// loopbackSameOrigin：页面就是本机网关自己发的（比如本机字幕页），Origin 和请求的 Host 一致，
// 且 Host 是回环地址的字面写法。只认字面回环地址，是为了挡 DNS 重绑定：那种请求的 Host 是攻击者的域名。
// 令牌照样要验，这里只放过 Origin 这一关。
func loopbackSameOrigin(r *http.Request, origin string) bool {
	if NormalizeOrigin(origin) != "http://"+strings.ToLower(r.Host) {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// NormalizeOrigin 统一大小写、去掉结尾斜杠，便于和白名单精确比较。
func NormalizeOrigin(o string) string { return strings.TrimRight(strings.ToLower(o), "/") }
