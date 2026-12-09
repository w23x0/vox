package main

// App 自己开内核接口：和 cmd/vox 同一套入口（gateway/entry）、同一个本机令牌，外部程序（Vencord 插件、dictate 这类）
// 连 App 就能用 App 里配好的模型，不用另起一个 vox 进程、也不用再填一遍密钥。默认开着、只听 127.0.0.1。
//
// 别的机器连本机走另一个入口：熟人配对的节点入口（app/pairing），单独的端口，只在配对插件在跑时打开，
// 只放行熟人名单里的机器。本机令牌不会因此暴露到网络上。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/app/pluginapi"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/entry"
	"github.com/w23x0/Vox/stream"
)

// apiAddr 和 cmd/vox 的默认监听地址相同：外部程序不用关心连的是 App 还是 vox 命令行。
// 两个同时开时后开的那个会因端口被占而起不来，界面上会提示。
const apiAddr = "127.0.0.1:8080"

// apiFile 是接口设置在磁盘上的样子（$XDG_CONFIG_HOME/vox/app-api.json，权限 0600）。
// 存后端而不是前端 localStorage：熟人名单决定谁能用你的模型额度，不该放在网页存储里。
// 熟人配对的设置（端口、地址、名单和凭证）平铺在同一个文件里。以前节点入口放行名单的老字段（node_open / node_port / allow）
// 不再读：那时 talk 还没接上，名单里的机器从来连不进来。
type apiFile struct {
	Disabled bool `json:"disabled,omitempty"` // 本机接口默认开，所以存「关」
	pairing.Settings
}

// APIStatus 是给「接口」设置页看的状态。令牌本身不给前端：复制由后端直接写剪贴板。
type APIStatus struct {
	Enabled   bool   `json:"enabled"`
	Listening bool   `json:"listening"`
	Addr      string `json:"addr"`
	TokenFile string `json:"tokenFile"`
	Error     string `json:"error,omitempty"` // 开不起来的原因（端口被占等）
}

type apiState struct {
	mu        sync.Mutex
	path      string // 设置文件
	cfg       apiFile
	srv       *http.Server
	err       string
	token     string
	tokenFile string
	// pair 是熟人配对的 Core（节点入口、名单、talk）；启动时就建好（机器身份读不到时它报不可用），之后不换，读它不用拿 mu。
	pair *pairing.Host
}

func apiConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "app-api.json"), nil
}

func loadAPIFile(path string) (apiFile, error) {
	var f apiFile
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s 内容损坏：%w", path, err)
	}
	return f, nil
}

func saveAPIFile(path string, f apiFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// startAPI 在启动时读设置、准备令牌和机器身份，默认把本机接口开起来；熟人配对的节点入口等配对插件来开。
// 任何一步失败都只记在状态里，不影响 App 其余部分。
func (s *VoxService) startAPI() {
	a := &s.api
	a.mu.Lock()
	defer a.mu.Unlock()
	var id *stream.Identity
	var revocations string
	if p, err := stream.DefaultIdentityPath(); err == nil {
		if id, err = stream.LoadOrCreateIdentity(p); err == nil {
			// 和 vox 命令行用同一个撤销名单（vox token revoke 写的那个）：同一个机器身份签出的凭证，在哪边撤销都算。
			revocations = filepath.Join(filepath.Dir(p), "revoked")
		} else {
			log.Printf("机器身份：%v", err)
		}
	}
	p, err := apiConfigPath()
	if err == nil {
		a.path = p
		a.cfg, err = loadAPIFile(p)
	}
	if err != nil {
		a.err = err.Error()
		a.path = "" // 设置读不出来时不写，免得把用户的文件覆盖成空的
	}
	a.pair = s.newPairing(id, revocations, a.cfg.Settings, a.savePairing)
	if err == nil && !a.cfg.Disabled {
		a.listenLocked(s)
	}
}

// currentTenant 给节点入口用：每次调用现取。换密钥只原地换租户的 profile（engine.Tenant.Replace），新会话自然用新的。
// 没有任何模型也照样给：熟人自己调好、只把字幕发过来时本机不需要模型。
func (s *VoxService) currentTenant() (*engine.Tenant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tenant == nil {
		return nil, errors.New("内核还没准备好")
	}
	return s.tenant, nil
}

// savePairing 把熟人配对的设置并进设置文件。由 pairing 在改设置时调用（它持有自己的锁，这里只拿 a.mu）。
func (a *apiState) savePairing(ns pairing.Settings) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.path == "" {
		return errors.New("接口设置不可用：" + a.err)
	}
	next := a.cfg
	next.Settings = ns
	if err := saveAPIFile(a.path, next); err != nil {
		return err
	}
	a.cfg = next
	return nil
}

// listenLocked 开接口。调用方持有 a.mu。
func (a *apiState) listenLocked(s *VoxService) {
	a.err = ""
	if a.token == "" {
		p, err := gateway.DefaultTokenPath()
		if err == nil {
			a.tokenFile = p
			a.token, err = gateway.LoadOrCreateToken(p)
		}
		if err != nil {
			a.err = "本机令牌：" + err.Error()
			return
		}
	}
	h, err := apiHandler(s, a.token)
	if err != nil {
		a.err = err.Error()
		return
	}
	ln, err := net.Listen("tcp", apiAddr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			a.err = apiAddr + " 已被占用（可能开着 vox 命令行或另一个 App），接口没有打开"
		} else {
			a.err = err.Error()
		}
		return
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	a.srv = srv
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("接口：%v", err)
			a.mu.Lock()
			if a.srv == srv {
				a.srv, a.err = nil, err.Error()
			}
			a.mu.Unlock()
		}
	}()
	log.Printf("接口已打开：http://%s（令牌在 %s）", apiAddr, a.tokenFile)
}

// closeLocked 关接口。正在进行的 WebSocket / WebRTC 连接被 hijack 了，Shutdown 管不到，
// 它们在租户关闭或会话结束时随之结束。
func (a *apiState) closeLocked() {
	if a.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = a.srv.Shutdown(ctx)
	a.srv = nil
}

// apiHandler 组装本机接口：和 cmd/vox 同一套（gateway/entry）。
// 所有请求都落在 App 的租户 "local" 上：按 ID 每次现查；换密钥只原地换它的 profile，进行中的会话不受影响，新会话用新配置。
// 外壳的插件接口（app/pluginapi：字幕订阅和推送、插件声音输入、本机字幕页）也挂在这里，同一个令牌。
func apiHandler(s *VoxService, token string) (http.Handler, error) {
	c := s.captions()
	var page fs.FS
	if sub, err := fs.Sub(assets, "frontend/dist"); err == nil {
		page = sub
	}
	return entry.New(entry.Config{Engine: s.eng, DefaultTenant: tenantID, Token: token,
		Extra: pluginapi.Routes(pluginapi.Config{
			Bus: c.bus, Inputs: c.inputs, Reserved: shellStreams, Origins: gateway.DefaultOrigins, Page: page,
			Pairing: pairingAPI{s},
		})})
}

func (s *VoxService) closeAPI() {
	s.api.mu.Lock()
	s.api.closeLocked()
	n := s.api.pair
	s.api.mu.Unlock()
	if n != nil {
		n.Close()
	}
}

func (a *apiState) statusLocked() APIStatus {
	return APIStatus{
		Enabled:   !a.cfg.Disabled,
		Listening: a.srv != nil,
		Addr:      "http://" + apiAddr,
		TokenFile: a.tokenFile,
		Error:     a.err,
	}
}

// APIStatus 返回接口状态。
func (s *VoxService) APIStatus() APIStatus {
	s.api.mu.Lock()
	st := s.api.statusLocked()
	s.api.mu.Unlock()
	return st
}

// SetAPIEnabled 打开或关闭接口，并记住选择。
func (s *VoxService) SetAPIEnabled(on bool) (APIStatus, error) {
	a := &s.api
	a.mu.Lock()
	if a.path == "" {
		a.mu.Unlock()
		return s.APIStatus(), errors.New("接口设置不可用：" + a.err)
	}
	next := a.cfg
	next.Disabled = !on
	if err := saveAPIFile(a.path, next); err != nil {
		a.mu.Unlock()
		return s.APIStatus(), fmt.Errorf("保存接口设置失败：%w", err)
	}
	a.cfg = next
	a.closeLocked()
	a.err = ""
	if on {
		a.listenLocked(s)
	}
	a.mu.Unlock()
	return s.APIStatus(), nil
}

// CopyAPIToken 把本机令牌写进剪贴板。令牌不经过前端。
func (s *VoxService) CopyAPIToken() error {
	s.api.mu.Lock()
	tok := s.api.token
	s.api.mu.Unlock()
	if tok == "" {
		p, err := gateway.DefaultTokenPath()
		if err == nil {
			tok, err = gateway.LoadOrCreateToken(p)
		}
		if err != nil {
			return fmt.Errorf("读取本机令牌失败：%w", err)
		}
	}
	if !s.app.Clipboard.SetText(tok) {
		return errors.New("写入剪贴板失败")
	}
	return nil
}
