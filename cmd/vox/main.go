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
// 自家网关协议（/v1/unary、/v1/stream、/v1/ws、/v1/rtc/offer……）的版本见 gateway.ProtocolVersion（响应头 X-Vox-Protocol、GET /v1/protocol）。开发者文档在 docs/dev/。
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
//
// 节点之间互通（起点说话、终点看字），见 docs/dev/：
//
//	vox -addr 0.0.0.0:8787 -node                   # 开 /v1/node：持本机签的 talk 凭证的节点可以连进来（见下面的 -peer-*）
//	vox -addr 0.0.0.0:8787 -signal                 # 当常开节点：开 /v1/node/signal，替别的节点牵线
//	vox -plan                                     # 单开只协商，不提供数据通道
//	vox -flow                                     # 开会话协商和多人信息流转发
//	vox -translate-config translate.json          # 指定代译模型、额度来源和限额
//	vox -relay                                    # 开 /v1/node 的字幕中继，仅限持相应凭证的两端
//	vox -node -register wss://常开节点/v1/node/signal -register-token-file sig.token
//	                                               # 挂到常开节点上，别人经它牵线后点对点连进来
//	vox id / vox token issue|revoke|show           # 机器 ID 和凭证，见 nodecmd.go
//	vox -node -peer-lang zh [-peer-token] [-peer-own P]
//	                                               # 对方节点说话、本机看字（talk，凭 -rights talk 凭证）；说话的一方用 vox speak，见 speakcmd.go
//
// /v1/node 和 /v1/node/signal 不要本机令牌：鉴权在节点协议里（凭证 + 机器身份证明）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/entry"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream/streamrtc"

	// 编进哪些 driver，就在这里空白 import——它们在 init() 里自行注册。
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/echo"
	_ "github.com/w23x0/Vox/drivers/gemini" // 仅对照文档 / SDK，未真测
	_ "github.com/w23x0/Vox/drivers/openai" // 仅对照文档 / SDK，未真测
)

// options 是服务端的命令行参数。
type options struct {
	addr, cfgPath, defTenant, tokenFile string
	origins, iceURLs                    []string

	identity, revocations           string
	node, signal, relay, plan, flow bool
	translateConfig                 string
	register, registerTok           string

	peerLang, peerOwn string
	peerToken         bool
}

func main() {
	if handled, err := subcommand(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "vox:", err)
			os.Exit(1)
		}
		return
	}
	var o options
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
	flag.StringVar(&o.identity, "identity", "", "机器身份文件；缺省 $XDG_CONFIG_HOME/vox/identity")
	flag.StringVar(&o.revocations, "revocations", "", "撤销名单文件（vox token revoke 写的）；缺省和身份文件同目录的 revoked")
	flag.BoolVar(&o.node, "node", false, "开节点入口 /v1/node：对方节点凭本机签的 talk 凭证连进来（-peer-* 决定怎么处理）；用 -tenant 租户的模型")
	flag.BoolVar(&o.signal, "signal", false, "当常开节点：开 /v1/node/signal，凭本机签的牵线凭证替别的节点交换连接信息")
	flag.StringVar(&o.translateConfig, "translate-config", "", "代译专用的模型和限额配置 JSON。未指定时关闭代译")
	flag.BoolVar(&o.plan, "plan", false, "开启多人需求协商和原双端协商。单独开启时不传内容")
	flag.BoolVar(&o.flow, "flow", false, "开启多人协商和按来源授权的信息流转发，需 session 与 flow 凭证")
	flag.BoolVar(&o.relay, "relay", false, "开 /v1/node 的译文字幕中继，凭本机签发的 caption 凭证收发")
	flag.StringVar(&o.register, "register", "", "挂到这个常开节点（ws(s)://…/v1/node/signal）上等对方节点点对点连进来；需要 -node")
	flag.StringVar(&o.registerTok, "register-token-file", "", "常开节点主人签给本机的牵线凭证文件")
	flag.StringVar(&o.peerLang, "peer-lang", "", "对方节点说话给本机看字时译成的语种（target_language）；空 = 模型默认")
	flag.BoolVar(&o.peerToken, "peer-token", false, "允许起点把语音交给本机、用他签的短期令牌替他调（起点付费）")
	flag.StringVar(&o.peerOwn, "peer-own", "", "允许用本机这个 profile 替起点调（本机出钱，只在他给不了令牌时用）；空 = 不允许")
	flag.Parse()
	o.addr, o.cfgPath, o.defTenant, o.tokenFile, o.origins, o.iceURLs = *addr, *cfgPath, *defTenant, *tokenFile, origins, iceURLs

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, o); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, o options) error {
	addr, cfgPath, defTenant, tokenFile, origins, iceURLs := o.addr, o.cfgPath, o.defTenant, o.tokenFile, o.origins, o.iceURLs
	if o.register != "" && !o.node {
		return errors.New("-register 需要同时开 -node（挂上常开节点是为了让对方节点连进本机）")
	}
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

	tenants, rtcCfg, err := loadGatewayConfig(cfgPath, o.translateConfig == "")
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

	// 只记 URL，不记凭据。
	var ice []string
	for _, s := range rtcCfg.ICEServers {
		ice = append(ice, s.URLs...)
	}
	log.Info("webrtc", "ice_servers", ice, "audio", rtcgw.AudioAvailable())
	if !rtcgw.AudioAvailable() {
		log.Warn("webrtc", "err", rtcgw.ErrAudioUnavailable)
	}

	var extra []entry.Route
	var nodeSrv *nodegw.Server
	var rv *node.Rendezvous
	var revocations *nodegw.RevocationFile
	var translationEngine *engine.Engine
	if o.node || o.signal || o.relay || o.plan || o.flow || o.translateConfig != "" {
		id, idPath, err := loadIdentity(o.identity)
		if err != nil {
			return err
		}
		if o.revocations == "" {
			o.revocations = defaultRevocations(idPath)
		}
		revocations = nodegw.NewRevocationFile(o.revocations)
		revoked := revocations.Revoked
		log.Info("node identity", "id", id.ID(), "revocations", o.revocations)
		if o.node || o.relay || o.plan || o.flow || o.translateConfig != "" {
			nodeSrv = &nodegw.Server{Identity: id, Revoked: revoked}
			extra = append(extra, entry.Route{Method: "GET", Path: nodegw.Path, Handler: nodegw.Handler(nodeSrv), Public: true})
		}
		relay := new(captiongw.Server)
		var translator *captiongw.Translator
		if o.translateConfig != "" {
			translator, translationEngine, err = loadTranslation(o.translateConfig, relay, log)
			if err != nil {
				return err
			}
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = translationEngine.Shutdown(ctx)
			}()
			nodeSrv.Translate = translator.Serve
			nodeSrv.Caption = relay.Receive
		}
		if o.relay {
			nodeSrv.Caption = relay.Serve
		}
		if o.plan {
			nodeSrv.Plan = captiongw.NewPlanner(relay, o.relay, translator, nodeSrv.Check).Serve
		}
		if o.plan || o.flow {
			flows := &flowgw.Server{Relay: o.flow, Check: nodeSrv.Check}
			nodeSrv.Session = flows.ServeSession
			if translator != nil {
				flows.Processor = translator
			}
			if o.flow || translator != nil {
				nodeSrv.Flow = flows.ServeFlow
			}
		}
		if o.node {
			t, ok := eng.Tenant(defTenant)
			if !ok {
				return fmt.Errorf("-node：没有租户 %q", defTenant)
			}
			nodeSrv.Tenant = t
			if o.peerOwn != "" {
				if _, ok := t.Profile(o.peerOwn); !ok {
					return fmt.Errorf("-peer-own：租户 %q 没有 profile %q", defTenant, o.peerOwn)
				}
			}
			viewer := &peergw.Viewer{
				Target: o.peerLang, Log: log,
				Policy: func(node.Caller) peergw.Policy { return peergw.Policy{Token: o.peerToken, Own: o.peerOwn} },
				OnTalk: func(tk *peergw.Talk) {
					sub := tk.Session.Subscribe(queue.Reliable, 512, contract.KindText)
					go func() {
						for f := range sub.C() {
							if line, ok := captionLine(f); ok {
								log.Info("peer caption", "from", tk.Caller, "text", line)
							}
						}
					}()
				},
			}
			nodeSrv.Talk = viewer.Serve
		}
		if o.signal {
			rv = node.NewRendezvous(node.AcceptOptions{Identity: id, Revoked: revoked})
			extra = append(extra, entry.Route{Method: "GET", Path: nodegw.SignalPath, Handler: nodegw.SignalHandler(rv), Public: true})
		}
	}
	handler, err := entry.New(entry.Config{
		Engine: eng, DefaultTenant: defTenant, Token: token, Origins: origins, RTC: rtcCfg, Extra: extra,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// hijack 后 HTTP Shutdown 不再管理节点连接。把进程退出也接到各自的请求上下文。
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		log.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// 先关引擎：所有会话取消，WebSocket/WebRTC 这类被 hijack、srv.Shutdown 管不到的连接随之结束；
		// 再让 HTTP 服务器优雅退出。
		if translationEngine != nil {
			if err := translationEngine.Shutdown(sctx); err != nil {
				log.Warn("translation shutdown", "err", err)
			}
		}
		if err := eng.Shutdown(sctx); err != nil {
			log.Warn("engine shutdown", "err", err)
		}
		_ = srv.Shutdown(sctx)
	}()

	if nodeSrv != nil || rv != nil {
		// 撤销名单改了（vox token revoke）之后，进行中的会话也要断开，不只拦新连接。
		go func() {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					revocations.Refresh()
					n := 0
					if nodeSrv != nil {
						n += nodeSrv.Recheck()
					}
					if rv != nil {
						n += rv.Recheck()
					}
					if n > 0 {
						log.Info("node", "cut_revoked_calls", n)
					}
				}
			}
		}()
	}

	if o.register != "" {
		b, err := os.ReadFile(o.registerTok)
		if err != nil {
			return fmt.Errorf("-register-token-file：%w", err)
		}
		var rtc streamrtc.Config
		for _, u := range iceURLs {
			rtc.ICEServers = append(rtc.ICEServers, webrtcICE(u))
		}
		go func() {
			err := nodeSrv.Register(ctx, nodegw.RegisterOptions{
				URL: o.register, Token: strings.TrimSpace(string(b)), RTC: rtc,
				OnState: func(ok bool, err error) { log.Info("rendezvous", "url", o.register, "registered", ok, "err", err) },
			})
			if err != nil && ctx.Err() == nil {
				log.Error("rendezvous", "url", o.register, "err", err)
			}
		}()
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Info("listening", "addr", listener.Addr().String(), "drivers", contract.Drivers())
	if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped // ListenAndServe 在 Shutdown 一开始就返回了，等收尾真正做完再退出进程
	return nil
}

func loadConfig(path string) ([]engine.TenantConfig, rtcgw.Config, error) {
	return loadGatewayConfig(path, true)
}

// 代译使用独立配置，避免通用网关自动拿同一个环境变量开放第二条调用入口。
func loadGatewayConfig(path string, useEnvironment bool) ([]engine.TenantConfig, rtcgw.Config, error) {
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
	if useEnvironment && os.Getenv("DASHSCOPE_API_KEY") != "" {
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
	attrs := []any{"tenant", s.Tenant, "session", s.ID, "profile", s.Profile, "via", s.Via,
		"caller", s.Caller, "upstream", s.Upstream, "mode", s.Mode,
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

func webrtcICE(u string) webrtc.ICEServer { return webrtc.ICEServer{URLs: []string{u}} }
