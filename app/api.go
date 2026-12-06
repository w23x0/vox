package main

// App 自己开内核接口：和 cmd/vox 同一套入口、同一个本机令牌，外部程序（Vencord 插件、dictate 这类）
// 连 App 就能用 App 里配好的模型，不用另起一个 vox 进程、也不用再填一遍密钥。
//
// 默认开着、只听 127.0.0.1：别的机器连不进来。白名单这一期只做界面和存储，
// 真正按机器身份放行要等内核的节点入口（gateway/nodegw，跨机器调模型那一项）合进来后接到它的准入检查上。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/compatgw"
	"github.com/w23x0/Vox/gateway/httpgw"
	"github.com/w23x0/Vox/gateway/rtcgw"
	"github.com/w23x0/Vox/gateway/wsgw"
	"github.com/w23x0/Vox/stream"
)

// apiAddr 和 cmd/vox 的默认监听地址相同：外部程序不用关心连的是 App 还是 vox 命令行。
// 两个同时开时后开的那个会因端口被占而起不来，界面上会提示。
const apiAddr = "127.0.0.1:8080"

// Machine 是白名单里的一台机器。ID 是对方的机器身份（stream.Identity.ID()，Ed25519 公钥）。
type Machine struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
}

// apiFile 是接口设置在磁盘上的样子（$XDG_CONFIG_HOME/vox/app-api.json，权限 0600）。
// 存后端而不是前端 localStorage：白名单决定谁能用你的模型额度，不该放在网页存储里。
type apiFile struct {
	Disabled bool      `json:"disabled,omitempty"` // 默认开，所以存「关」
	Allow    []Machine `json:"allow,omitempty"`
}

// APIStatus 是给「接口」设置页看的状态。令牌本身不给前端：复制令牌由后端直接写剪贴板。
type APIStatus struct {
	Enabled   bool      `json:"enabled"`
	Listening bool      `json:"listening"`
	Addr      string    `json:"addr"`
	TokenFile string    `json:"tokenFile"`
	Error     string    `json:"error,omitempty"` // 开不起来的原因（端口被占等）
	MachineID string    `json:"machineId"`       // 本机的机器身份，给别的机器加白名单用
	Allow     []Machine `json:"allow"`
	// Enforced 表示白名单是否已经真正生效。现在总是 false：只有本机能连，名单先存着。
	Enforced bool `json:"enforced"`
}

type apiState struct {
	mu        sync.Mutex
	path      string // 设置文件
	cfg       apiFile
	srv       *http.Server
	err       string
	token     string
	tokenFile string
	machineID string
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

// startAPI 在启动时读设置、准备令牌和机器身份，默认把接口开起来。任何一步失败都只记在状态里，不影响 App 其余部分。
func (s *VoxService) startAPI() {
	a := &s.api
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, err := apiConfigPath(); err != nil {
		a.err = err.Error()
		return
	} else {
		a.path = p
	}
	cfg, err := loadAPIFile(a.path)
	if err != nil {
		a.err = err.Error()
		return
	}
	a.cfg = cfg
	if p, err := stream.DefaultIdentityPath(); err == nil {
		if id, err := stream.LoadOrCreateIdentity(p); err == nil {
			a.machineID = id.ID()
		} else {
			log.Printf("机器身份：%v", err)
		}
	}
	if !a.cfg.Disabled {
		a.listenLocked(s)
	}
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

// apiHandler 组装入口，和 cmd/vox 里的一样（那边改了入口这里要跟着改，见 ROADMAP 已知问题）。
// 所有请求都落在 App 的租户 "local" 上：换密钥会重建这个租户，按 ID 每次现查，所以总是用最新的。
func apiHandler(s *VoxService, token string) (http.Handler, error) {
	resolve := gateway.HeaderResolver(s.eng, tenantID)
	rtc, err := rtcgw.New(resolve, rtcgw.Config{})
	if err != nil {
		return nil, err
	}
	origins := gateway.DefaultOrigins
	compat := compatgw.New(resolve, origins)
	mux := http.NewServeMux()
	mux.Handle("/", httpgw.New(resolve))
	for _, p := range compatgw.Paths {
		mux.Handle(p, compat)
	}
	mux.Handle("GET /v1/ws", wsgw.New(resolve, origins))
	mux.Handle("POST /v1/rtc/offer", rtc)
	return gateway.Guard(mux, gateway.GuardConfig{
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
	}), nil
}

func (s *VoxService) closeAPI() {
	s.api.mu.Lock()
	defer s.api.mu.Unlock()
	s.api.closeLocked()
}

func (a *apiState) statusLocked() APIStatus {
	return APIStatus{
		Enabled:   !a.cfg.Disabled,
		Listening: a.srv != nil,
		Addr:      "http://" + apiAddr,
		TokenFile: a.tokenFile,
		Error:     a.err,
		MachineID: a.machineID,
		Allow:     slices.Clone(a.cfg.Allow),
	}
}

// APIStatus 返回接口状态。
func (s *VoxService) APIStatus() APIStatus {
	s.api.mu.Lock()
	defer s.api.mu.Unlock()
	return s.api.statusLocked()
}

// SetAPIEnabled 打开或关闭接口，并记住选择。
func (s *VoxService) SetAPIEnabled(on bool) (APIStatus, error) {
	a := &s.api
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.path == "" {
		return a.statusLocked(), errors.New("接口设置不可用：" + a.err)
	}
	next := a.cfg
	next.Disabled = !on
	if err := saveAPIFile(a.path, next); err != nil {
		return a.statusLocked(), fmt.Errorf("保存接口设置失败：%w", err)
	}
	a.cfg = next
	a.closeLocked()
	a.err = ""
	if on {
		a.listenLocked(s)
	}
	return a.statusLocked(), nil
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

// AddAllowedMachine 把一台机器加进白名单。id 是对方「接口」页上显示的机器身份。
func (s *VoxService) AddAllowedMachine(id, name string) (APIStatus, error) {
	id, name = strings.TrimSpace(id), strings.TrimSpace(name)
	if err := checkMachineID(id); err != nil {
		return s.APIStatus(), err
	}
	if name == "" {
		return s.APIStatus(), errors.New("请给这台机器起个名字，方便以后认出来")
	}
	return s.editAllow(func(list []Machine) ([]Machine, error) {
		if id == s.api.machineID {
			return nil, errors.New("这是本机的身份，本机本来就能连")
		}
		if slices.ContainsFunc(list, func(m Machine) bool { return m.ID == id }) {
			return nil, errors.New("这台机器已经在名单里了")
		}
		return append(list, Machine{ID: id, Name: name, Added: time.Now()}), nil
	})
}

// RemoveAllowedMachine 从白名单里删掉一台机器。
func (s *VoxService) RemoveAllowedMachine(id string) (APIStatus, error) {
	return s.editAllow(func(list []Machine) ([]Machine, error) {
		return slices.DeleteFunc(list, func(m Machine) bool { return m.ID == id }), nil
	})
}

func (s *VoxService) editAllow(f func([]Machine) ([]Machine, error)) (APIStatus, error) {
	a := &s.api
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.path == "" {
		return a.statusLocked(), errors.New("接口设置不可用：" + a.err)
	}
	list, err := f(slices.Clone(a.cfg.Allow))
	if err != nil {
		return a.statusLocked(), err
	}
	next := a.cfg
	next.Allow = list
	if err := saveAPIFile(a.path, next); err != nil {
		return a.statusLocked(), fmt.Errorf("保存白名单失败：%w", err)
	}
	a.cfg = next
	return a.statusLocked(), nil
}

// checkMachineID 检查机器身份的格式：Ed25519 公钥（32 字节）的 base64url，无填充，和 stream.Identity.ID() 一致。
func checkMachineID(id string) error {
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(b) != 32 {
		return errors.New("机器身份格式不对：应是对方「接口」页上显示的那一串（43 个字符）")
	}
	return nil
}
