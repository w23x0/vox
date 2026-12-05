// Command vox 启动 Vox 内核，挂上 HTTP / WebSocket / WebRTC 三个入口。
//
//	vox -addr :8080                   # 默认单租户 "local"：echo，以及（有密钥时）qwen、livetranslate
//	vox -config tenants.json          # 多租户：{"tenants":[{"id":"…","profiles":{…}}]}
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
	"github.com/w23x0/Vox/gateway/httpgw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/gateway/wsgw"

	// 编进哪些 driver，就在这里空白 import——它们在 init() 里自行注册。
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/echo"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "监听地址")
	cfgPath := flag.String("config", "", "租户配置 JSON；不给则使用内置单租户 local")
	defTenant := flag.String("tenant", "local", "请求未带 X-Vox-Tenant 头时使用的租户")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, *addr, *cfgPath, *defTenant); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, addr, cfgPath, defTenant string) error {
	tenants, err := loadTenants(cfgPath)
	if err != nil {
		return err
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
	rtc, err := rtcgw.New(resolve)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/", httpgw.New(resolve))
	mux.Handle("GET /v1/ws", wsgw.New(resolve))
	mux.Handle("POST /v1/rtc/offer", rtc)

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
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

func loadTenants(path string) ([]engine.TenantConfig, error) {
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var f struct {
			Tenants []engine.TenantConfig `json:"tenants"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, err
		}
		return f.Tenants, nil
	}
	local := engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}}
	if os.Getenv("DASHSCOPE_API_KEY") != "" {
		local.Profiles["qwen"] = engine.Profile{Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-flash"}`)}
		local.Profiles["livetranslate"] = engine.Profile{Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime"}`)}
	}
	return []engine.TenantConfig{local}, nil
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
	h.log.Info("usage", "session", s.ID, "in_tokens", u.InputTokens, "out_tokens", u.OutputTokens)
}

func (h logHooks) SessionEnd(s engine.SessionInfo, st engine.Stats, err error) {
	h.log.Info("session end", "tenant", s.Tenant, "session", s.ID, "profile", s.Profile, "mode", s.Mode,
		"dur", st.Duration, "in", st.FramesIn, "out", st.FramesOut, "in_dropped", st.InDropped, "err", err)
}
