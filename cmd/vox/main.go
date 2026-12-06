// Command vox 启动 Vox 内核，挂上 HTTP / WebSocket / WebRTC 三个入口。
//
//	vox -addr :8080                   # 默认单租户 "local"：echo，以及（有密钥时）qwen、livetranslate
//	vox -config tenants.json          # 多租户：{"tenants":[{"id":"…","profiles":{…}}]}
//
// 除 /healthz 外所有路由都要本机令牌（Authorization: Bearer <令牌> 或 x-api-key: <令牌>，/v1/ws 也可用 ?token=）。
// 令牌首次启动时生成，存在 -token-file（缺省 ~/.config/vox/token）。
// 兼容客户端（OpenAI Chat Completions / Responses、Anthropic Messages）：API Key 填令牌，model 填 profile 名；
// base_url 在 OpenAI SDK 里填 http://<addr>/v1，在 Anthropic SDK 里填 http://<addr>。
// OpenAI Realtime（WebSocket，/v1/realtime?model=<profile>）同样用 OpenAI SDK 连；浏览器里令牌也可以放进
// 子协议 "openai-insecure-api-key.<令牌>"（OpenAI 的写法）。
//
// 兼容接口和字幕快照格式承诺稳定；自家网关协议（/v1/unary、/v1/stream、/v1/ws、/v1/rtc/offer……）是试验性的，
// 版本见 gateway.ProtocolVersion（响应头 X-Vox-Protocol、GET /v1/protocol）。开发者文档在 docs/dev/。
//
// WebRTC 的 ICE 服务器缺省为空（只用本机地址候选，本机/局域网够用）。跨 NAT 时：
//
//	vox -ice-server stun:stun.example.org:3478     # 可重复；只写 URL
//
// TURN 需要凭据，写在 -config 文件里（不放命令行，免得被 ps 看到）：
//
//	{"tenants":[…], "webrtc":{"ice_servers":[{"urls":["turn:turn.example.org:3478"],"username":"…","credential":"…"}]}}
//
// WebRTC 音频需要 cgo + libopus 构建（CGO_ENABLED=0 或 -tags noopus 的构建里只有 DataChannel 可用）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/compatgw"
	"github.com/w23x0/Vox/gateway/httpgw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/gateway/wsgw"

	// 编进哪些 driver，就在这里空白 import——它们在 init() 里自行注册。
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/echo"
	_ "github.com/w23x0/Vox/drivers/gemini" // 仅对照文档 / SDK，未真测
	_ "github.com/w23x0/Vox/drivers/openai" // 仅对照文档 / SDK，未真测
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "监听地址")
	cfgPath := flag.String("config", "", "租户配置 JSON；不给则使用内置单租户 local")
	defTenant := flag.String("tenant", "local", "请求未带 X-Vox-Tenant 头时使用的租户")
	tokenFile := flag.String("token-file", "", "本机令牌文件；缺省 $XDG_CONFIG_HOME/vox/token，不存在就生成")
	origins := append([]string(nil), gateway.DefaultOrigins...)
	flag.Func("allow-origin", "额外放行的浏览器 Origin（scheme://host[:port]，可重复）", func(v string) error {
		origins = append(origins, v)
		return nil
	})
	var iceURLs []string
	flag.Func("ice-server", "WebRTC 的 STUN/TURN 服务器 URL（可重复）；TURN 凭据写在 -config 文件的 webrtc.ice_servers 里", func(v string) error {
		iceURLs = append(iceURLs, v)
		return nil
	})
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, *addr, *cfgPath, *defTenant, *tokenFile, origins, iceURLs); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, addr, cfgPath, defTenant, tokenFile string, origins, iceURLs []string) error {
	if tokenFile == "" {
		p, err := gateway.DefaultTokenPath()
		if err != nil {
			return err
		}
		tokenFile = p
	}
	token, err := gateway.LoadOrCreateToken(tokenFile)
	if err != nil {
		return err
	}
	// 只打印路径：日志常被贴到 issue 里，令牌本身不能进日志。
	log.Info("auth", "token_file", tokenFile, "allowed_origins", origins)

	tenants, rtcCfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	for _, u := range iceURLs {
		rtcCfg.ICEServers = append(rtcCfg.ICEServers, rtcgw.ICEServer{URLs: []string{u}})
	}
	eng := engine.New(logHooks{log: log})
	for _, tc := range tenants {
		t, err := eng.AddTenant(tc)
		if err != nil {
			return err
		}
		log.Info("tenant", "id", t.ID(), "profiles", t.Profiles())
	}

	resolve := gateway.HeaderResolver(eng, defTenant)
	rtc, err := rtcgw.New(resolve, rtcCfg)
	if err != nil {
		return err
	}
	// 只记 URL，不记凭据。
	var ice []string
	for _, s := range rtcCfg.ICEServers {
		ice = append(ice, s.URLs...)
	}
	log.Info("webrtc", "ice_servers", ice, "audio", rtcgw.AudioAvailable())
	if !rtcgw.AudioAvailable() {
		log.Warn("webrtc", "err", rtcgw.ErrAudioUnavailable)
	}
	compat := compatgw.New(resolve, origins)
	mux := http.NewServeMux()
	mux.Handle("/", httpgw.New(resolve))
	for _, p := range compatgw.Paths {
		mux.Handle(p, compat)
	}
	mux.Handle("GET /v1/ws", wsgw.New(resolve, origins))
	mux.Handle("POST /v1/rtc/offer", rtc)

	// Guard 套在整个 mux 外面（预检要先于按方法分发的路由应答），见 gateway.Guard。
	handler := gateway.Guard(mux, gateway.GuardConfig{
		Token:   token,
		Origins: origins,
		Public:  func(r *http.Request) bool { return r.URL.Path == "/healthz" },
		Deny: func(w http.ResponseWriter, r *http.Request, code int, msg string) {
			if compatgw.Owns(r.URL.Path) {
				compatgw.Deny(w, r, code, msg)
				return
			}
			gateway.DenyJSON(w, r, code, msg)
		},
	})

	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// 先关引擎：所有会话取消，WebSocket/WebRTC 这类被 hijack、srv.Shutdown 管不到的连接随之结束；
		// 再让 HTTP 服务器优雅退出。
		if err := eng.Shutdown(sctx); err != nil {
			log.Warn("engine shutdown", "err", err)
		}
		_ = srv.Shutdown(sctx)
	}()

	log.Info("listening", "addr", addr, "drivers", contract.Drivers())
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped // ListenAndServe 在 Shutdown 一开始就返回了，等收尾真正做完再退出进程
	return nil
}

func loadConfig(path string) ([]engine.TenantConfig, rtcgw.Config, error) {
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, rtcgw.Config{}, err
		}
		var f struct {
			Tenants []engine.TenantConfig `json:"tenants"`
			WebRTC  rtcgw.Config          `json:"webrtc"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, rtcgw.Config{}, err
		}
		return f.Tenants, f.WebRTC, nil
	}
	local := engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}}
	if os.Getenv("DASHSCOPE_API_KEY") != "" {
		local.Profiles["qwen"] = engine.Profile{Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-flash"}`)}
		local.Profiles["livetranslate"] = engine.Profile{Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime"}`)}
	}
	return []engine.TenantConfig{local}, rtcgw.Config{}, nil
}

// logHooks 把钩子打到日志，演示用量/延迟从哪里取。
type logHooks struct {
	engine.NopHooks // 嵌入：没重写的方法沿用空实现
	log             *slog.Logger
}

func (h logHooks) FirstOutput(s engine.SessionInfo, d time.Duration) {
	h.log.Info("first output", "session", s.ID, "profile", s.Profile, "latency", d)
}

func (h logHooks) Usage(s engine.SessionInfo, u contract.Usage) {
	h.log.Info("usage", "session", s.ID, "delta", usageJSON(u))
}

// usageJSON 只列出非零的计价项（Usage 的 JSON 标签都带 omitempty）。
func usageJSON(u contract.Usage) string {
	b, _ := json.Marshal(u)
	return string(b)
}

// SessionEnd 是记账的接入点：每次调用结束（含出错、取消）都恰好一次，带累计用量和费用。
func (h logHooks) SessionEnd(s engine.SessionInfo, st engine.Stats, err error) {
	attrs := []any{"tenant", s.Tenant, "session", s.ID, "profile", s.Profile, "upstream", s.Upstream, "mode", s.Mode,
		"dur", st.Duration, "in", st.FramesIn, "out", st.FramesOut, "in_dropped", st.InDropped, "err", err}
	if st.UsageReported {
		attrs = append(attrs, "usage", usageJSON(st.Usage))
	}
	if st.Cost.Err != nil {
		attrs = append(attrs, "cost_err", st.Cost.Err)
	} else {
		attrs = append(attrs, "cost", st.Cost.Amount, "currency", st.Cost.Currency)
	}
	h.log.Info("session end", attrs...)
}
