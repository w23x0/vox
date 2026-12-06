// Package nodeentry 是桌面 App 的节点入口：让主人明确允许的机器凭机器凭证连进来，借本机的模型。
//
// 为什么单独开一个端口、而不是把本机接口（127.0.0.1:8080）改听所有地址：本机接口靠本机令牌鉴权，
// 那把令牌是给本机插件用的，不该暴露到网络上。节点入口只挂 /v1/node 一个路径，鉴权全在节点协议里
// （主人签的凭证 + 对方证明自己是凭证绑定的那台机器），本机接口照旧只听本机。默认关着。
//
// 放行要同时满足两件事：
//   - 凭证：本机签发、没过期、没撤销，绑定在对方机器上（拿到凭证的别人用不了）；
//   - 名单：对方的机器身份此刻还在主人的名单里。
//
// 加进名单时签一张凭证交给对方；移出名单时撤销它，并立即断开那台机器正在进行的会话。
// 只靠凭证的话，主人想收回就得等凭证过期；只靠名单的话，对方没法证明自己是谁。
//
// 名单里每台机器还有一个开关「可以给我送字」：开着时对方说的话可以推到本机显示
// （对方自己推、托付中继推，或把声音交给本机调，都按「字是谁的」那台机器判断）。
// 凭证一律签成「调用 + 送字」，开关只在名单上：主人随时开关，不用重签、不用再发一次凭证。
//
// 这个包不依赖 Wails，界面绑定在 App 的 api.go 里；多进程联调也直接用它。
package nodeentry

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// DefaultPort 和开发者文档里 vox -node 的例子一致。
const DefaultPort = 8787

// DefaultTTL 是签给对方的凭证的有效期。名单才是主人收回的手段（移出即断），所以凭证不用很短；
// 但也不做永久的：机器丢了、主人忘了移出名单，凭证到期也会自己失效。
const DefaultTTL = 90 * 24 * time.Hour

// Machine 是名单里的一台机器。
type Machine struct {
	ID    string    `json:"id"` // 对方的机器身份（stream.Identity.ID()）
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
	// Token 是签给它的调用凭证。绑定了这台机器，别人拿到也用不了，所以和名单存在一起。
	Token   string    `json:"token,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	// Deliver 是「可以给我送字」：允许它把它说的话推到本机显示。默认关。
	Deliver bool `json:"deliver,omitempty"`
}

// Settings 是要存盘的设置（App 把它并进 app-api.json）。
type Settings struct {
	Open  bool      `json:"node_open,omitempty"` // 默认关
	Port  int       `json:"node_port,omitempty"` // 0 = DefaultPort
	Allow []Machine `json:"allow,omitempty"`
}

// MachineStatus 是给界面看的一台机器。凭证本身不给前端，复制时由后端直接写剪贴板。
type MachineStatus struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Added    time.Time `json:"added"`
	Expires  time.Time `json:"expires"`
	Expired  bool      `json:"expired"`
	HasToken bool      `json:"hasToken"`
	Active   int       `json:"active"` // 正在进行的会话数
	Deliver  bool      `json:"deliver"`
	// TokenDeliver：签给它的凭证带不带送字权限。早先签的凭证只有调用权限，要重新签发才能送字。
	TokenDeliver bool `json:"tokenDeliver"`
}

// Status 是节点入口的状态。
type Status struct {
	Available bool            `json:"available"` // 机器身份读到了才能开
	Open      bool            `json:"open"`
	Listening bool            `json:"listening"`
	Port      int             `json:"port"`
	URLs      []string        `json:"urls"` // 别的机器连这里用的地址（按本机网卡列）
	Error     string          `json:"error,omitempty"`
	Machines  []MachineStatus `json:"machines"`
}

// Options 配置 Host。
type Options struct {
	// Identity 是本机的机器身份，凭证由它签。nil 时节点入口不可用（其余功能照常）。
	Identity *stream.Identity
	// Revocations 是撤销名单文件，和 vox 命令行共用（vox token revoke 写的同一个）。
	Revocations string
	// Tenant 每次调用现取租户：App 换密钥会重建租户。
	Tenant   func() (*engine.Tenant, error)
	Settings Settings
	// Save 把设置存盘；改设置时先存再生效，存不下就不改。
	Save func(Settings) error
	TTL  time.Duration // 0 = DefaultTTL
	// Addr 覆盖监听地址（测试用回环地址）；空 = 所有地址上的 Port。
	Addr string
	// Inbox 收名单里的机器推给本机的字；nil 时本机不收字。
	Inbox nodegw.Inbox
}

// Host 管节点入口和名单。所有方法可并发调用。
type Host struct {
	o   Options
	srv *nodegw.Server

	done      chan struct{}
	closeOnce sync.Once

	mu   sync.Mutex
	cfg  Settings
	http *http.Server
	ln   net.Listener
	err  string
}

// New 按设置准备节点入口；设置里是开着的就直接开。开不起来只记在状态里。
func New(o Options) *Host {
	if o.TTL == 0 {
		o.TTL = DefaultTTL
	}
	h := &Host{o: o, cfg: o.Settings, done: make(chan struct{})}
	if o.Identity != nil {
		h.srv = &nodegw.Server{
			TenantFunc: o.Tenant,
			Identity:   o.Identity,
			Admit:      h.admit,
			Inbox:      o.Inbox,
			Limiter:    nodegw.NewLimiter(nodegw.DefaultLimits),
		}
		if o.Revocations != "" {
			h.srv.Revoked = nodegw.NewRevocationFile(o.Revocations).Revoked
			go h.watchRevocations()
		}
	}
	h.mu.Lock()
	if h.cfg.Open {
		h.listenLocked()
	}
	h.mu.Unlock()
	return h
}

// admit 只放行此刻还在名单里的机器。凭证（签名、过期、撤销、绑定）已由节点协议验过。
//
// 送字（以及替人送字的量往返）按「字是谁的」判断：Origin 那台要在名单里且开了「可以给我送字」；
// 替它推的中继不用在名单里，它拿的是 Origin 往下分的凭证和来源证明，节点协议已经验过。
func (h *Host) admit(c node.Caller, req node.Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.http == nil {
		return errors.New("节点入口已关闭")
	}
	who, deliver := c.ID, req.Op == node.OpDeliver
	if c.Origin != "" {
		who, deliver = c.Origin, true
	}
	i := slices.IndexFunc(h.cfg.Allow, func(m Machine) bool { return m.ID == who })
	if i < 0 {
		return errors.New("这台机器不在主人的允许名单里")
	}
	if deliver && !h.cfg.Allow[i].Deliver {
		return fmt.Errorf("主人没有允许「%s」给本机送字", h.cfg.Allow[i].Name)
	}
	return nil
}

func (h *Host) port() int {
	if h.cfg.Port != 0 {
		return h.cfg.Port
	}
	return DefaultPort
}

func (h *Host) listenLocked() {
	h.err = ""
	if h.srv == nil {
		h.err = "读不到本机的机器身份，节点入口开不了"
		return
	}
	addr := h.o.Addr
	if addr == "" {
		addr = ":" + strconv.Itoa(h.port())
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			h.err = fmt.Sprintf("端口 %d 已被占用（可能开着 vox -node），换一个端口试试", h.port())
		} else {
			h.err = err.Error()
		}
		return
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+nodegw.Path, nodegw.Handler(h.srv))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	h.http, h.ln = srv, ln
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.mu.Lock()
			if h.http == srv {
				h.http, h.ln, h.err = nil, nil, err.Error()
			}
			h.mu.Unlock()
		}
	}()
}

// closeLocked 关监听并断开所有进行中的调用（WebSocket 被 hijack 了，Shutdown 管不到它们）。
func (h *Host) closeLocked() {
	if h.http == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = h.http.Shutdown(ctx)
	h.http, h.ln = nil, nil
}

// watchRevocations 每秒重查一次进行中的调用：撤销名单是和 vox 命令行共用的文件，
// 在命令行里 vox token revoke 也要能断开 App 上正在进行的会话（和 vox -node 的行为一致）。
func (h *Host) watchRevocations() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-t.C:
			h.recheck()
		}
	}
}

// Close 关掉节点入口（App 退出时），断开进行中的调用。不改存盘的设置。之后 Host 不再使用。
func (h *Host) Close() {
	h.closeOnce.Do(func() { close(h.done) })
	h.mu.Lock()
	h.closeLocked()
	h.mu.Unlock()
	h.recheck() // 没在听时 admit 一律不放行
}

func (h *Host) recheck() {
	if h.srv != nil {
		h.srv.Recheck()
	}
}

// Addr 返回实际监听的地址（测试用：端口给 0 时由系统分配）。没在听时为空。
func (h *Host) Addr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

// Status 返回当前状态。
func (h *Host) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.statusLocked()
}

func (h *Host) statusLocked() Status {
	active := map[string]int{}
	if h.srv != nil {
		for _, c := range h.srv.Active() {
			active[c.Caller]++
		}
	}
	now := time.Now()
	st := Status{
		Available: h.srv != nil,
		Open:      h.cfg.Open,
		Listening: h.http != nil,
		Port:      h.port(),
		Error:     h.err,
		Machines:  []MachineStatus{},
	}
	if st.Listening {
		st.URLs = urls(h.port())
	}
	for _, m := range h.cfg.Allow {
		st.Machines = append(st.Machines, MachineStatus{
			ID: m.ID, Name: m.Name, Added: m.Added, Expires: m.Expires,
			Expired: m.Token != "" && now.After(m.Expires), HasToken: m.Token != "", Active: active[m.ID],
			Deliver: m.Deliver, TokenDeliver: tokenDelivers(m.Token),
		})
	}
	return st
}

// change 改设置：先存盘，存成了才生效。
func (h *Host) change(f func(*Settings) error) error {
	next := h.cfg
	next.Allow = slices.Clone(h.cfg.Allow)
	if err := f(&next); err != nil {
		return err
	}
	if h.o.Save != nil {
		if err := h.o.Save(next); err != nil {
			return fmt.Errorf("保存设置失败：%w", err)
		}
	}
	h.cfg = next
	return nil
}

// SetOpen 打开或关闭节点入口。关的时候正在进行的会话一并断开。
func (h *Host) SetOpen(on bool) (Status, error) {
	h.mu.Lock()
	if on && h.srv == nil {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, errors.New("读不到本机的机器身份，节点入口开不了")
	}
	if err := h.change(func(s *Settings) error { s.Open = on; return nil }); err != nil {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, err
	}
	h.closeLocked()
	h.err = ""
	if on {
		h.listenLocked()
	}
	h.mu.Unlock()
	if !on {
		h.recheck()
	}
	return h.Status(), nil
}

// SetPort 换端口；开着的话按新端口重开（已连上的会话不受影响）。
func (h *Host) SetPort(port int) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if port < 1024 || port > 65535 {
		return h.statusLocked(), errors.New("端口要在 1024 到 65535 之间")
	}
	if port == DefaultPort {
		port = 0
	}
	if err := h.change(func(s *Settings) error { s.Port = port; return nil }); err != nil {
		return h.statusLocked(), err
	}
	if h.cfg.Open {
		h.closeLocked()
		h.listenLocked()
	}
	return h.statusLocked(), nil
}

// CheckID 检查机器身份的格式：Ed25519 公钥（32 字节）的 base64url，无填充，和 stream.Identity.ID() 一致。
func CheckID(id string) error {
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(b) != 32 {
		return errors.New("机器身份格式不对：应是对方「接口」页上显示的那一串（43 个字符）")
	}
	return nil
}

// tokenDelivers 看凭证带不带送字权限；解析不了当作不带。
func tokenDelivers(token string) bool {
	if token == "" {
		return false
	}
	tok, err := stream.ParseToken(token)
	return err == nil && tok.Rights()&stream.RightDeliver != 0
}

// issue 签一张只有 holder 那台机器能用的凭证：调用（本机所有模型，不限 profile）+ 送字。
// 送字放不放行看名单上的开关，凭证先带上，主人开关时不用重签。
func (h *Host) issue(holder string) (string, time.Time, error) {
	pub, err := stream.ParseID(holder)
	if err != nil {
		return "", time.Time{}, err
	}
	exp := time.Now().Add(h.o.TTL).Truncate(time.Second)
	tok, err := stream.Issue(h.o.Identity, stream.NodeAddr(h.o.Identity.PublicKey()), stream.Caveats{
		Rights: stream.RightCall | stream.RightDeliver, Holder: pub, NotAfter: exp,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return tok.String(), exp, nil
}

// revoke 把一张本机签出的凭证写进撤销名单。凭证解析不了（文件被手改坏了）就跳过：名单那一关照样拦着。
func (h *Host) revoke(token, note string) error {
	if token == "" || h.o.Revocations == "" {
		return nil
	}
	tok, err := stream.ParseToken(token)
	if err != nil {
		return nil
	}
	ids := tok.IDs()
	return nodegw.AppendRevocation(h.o.Revocations, ids[len(ids)-1], note)
}

// Add 把一台机器加进名单并签一张凭证给它。凭证用 Token 取（复制给对方）。
func (h *Host) Add(id, name string) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.srv == nil {
		return h.statusLocked(), errors.New("读不到本机的机器身份，没法给别的机器签凭证")
	}
	if err := CheckID(id); err != nil {
		return h.statusLocked(), err
	}
	if name == "" {
		return h.statusLocked(), errors.New("请给这台机器起个名字，方便以后认出来")
	}
	if id == h.o.Identity.ID() {
		return h.statusLocked(), errors.New("这是本机的身份，本机本来就能用")
	}
	if slices.ContainsFunc(h.cfg.Allow, func(m Machine) bool { return m.ID == id }) {
		return h.statusLocked(), errors.New("这台机器已经在名单里了")
	}
	tok, exp, err := h.issue(id)
	if err != nil {
		return h.statusLocked(), err
	}
	err = h.change(func(s *Settings) error {
		s.Allow = append(s.Allow, Machine{ID: id, Name: name, Added: time.Now(), Token: tok, Expires: exp})
		return nil
	})
	return h.statusLocked(), err
}

// Remove 把一台机器移出名单：撤销签给它的凭证，并立即断开它正在进行的会话。
func (h *Host) Remove(id string) (Status, error) {
	h.mu.Lock()
	i := slices.IndexFunc(h.cfg.Allow, func(m Machine) bool { return m.ID == id })
	if i < 0 {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, nil
	}
	m := h.cfg.Allow[i]
	if err := h.change(func(s *Settings) error { s.Allow = slices.Delete(s.Allow, i, i+1); return nil }); err != nil {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, err
	}
	// 名单已经改了，这时撤销失败也不影响拦截（admit 先拦），只是 vox 命令行那边不知道。
	rerr := h.revoke(m.Token, "App 移出名单："+m.Name)
	h.mu.Unlock()
	h.recheck() // admit 要拿锁，放锁后再查
	st := h.Status()
	if rerr != nil {
		return st, fmt.Errorf("已移出名单并断开，但写撤销名单失败：%w", rerr)
	}
	return st, nil
}

// SetDeliver 打开或关闭「可以给我送字」。关的时候它正在推进来的字立即断开。
func (h *Host) SetDeliver(id string, on bool) (Status, error) {
	h.mu.Lock()
	i := slices.IndexFunc(h.cfg.Allow, func(m Machine) bool { return m.ID == id })
	if i < 0 {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, errors.New("这台机器不在名单里")
	}
	err := h.change(func(s *Settings) error { s.Allow[i].Deliver = on; return nil })
	h.mu.Unlock()
	if err == nil && !on {
		h.recheck()
	}
	return h.Status(), err
}

// Renew 给名单里的一台机器重新签一张凭证（旧的撤销）：凭证快过期、或者对方说弄丢了时用。
func (h *Host) Renew(id string) (Status, error) {
	h.mu.Lock()
	i := slices.IndexFunc(h.cfg.Allow, func(m Machine) bool { return m.ID == id })
	if i < 0 {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, errors.New("这台机器不在名单里")
	}
	old := h.cfg.Allow[i]
	tok, exp, err := h.issue(id)
	if err == nil {
		err = h.change(func(s *Settings) error { s.Allow[i].Token, s.Allow[i].Expires = tok, exp; return nil })
	}
	if err != nil {
		st := h.statusLocked()
		h.mu.Unlock()
		return st, err
	}
	rerr := h.revoke(old.Token, "App 重新签发："+old.Name)
	h.mu.Unlock()
	h.recheck() // 用旧凭证的会话断开，对方要换新凭证重连
	st := h.Status()
	if rerr != nil {
		return st, fmt.Errorf("新凭证已签好，但旧凭证写撤销名单失败：%w", rerr)
	}
	return st, nil
}

// Token 返回签给某台机器的凭证（复制给对方用）。
func (h *Host) Token(id string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.cfg.Allow {
		if m.ID == id && m.Token != "" {
			return m.Token, nil
		}
	}
	return "", errors.New("这台机器还没有凭证，请先重新签发")
}

// Name 返回名单里给这台机器起的名字；不在名单里返回空。
func (h *Host) Name(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.cfg.Allow {
		if m.ID == id {
			return m.Name
		}
	}
	return ""
}

// urls 按本机网卡列出别的机器能连的地址：回环和链路本地地址对别的机器没用，不列。
func urls(port int) []string {
	var out []string
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || !ipn.IP.IsGlobalUnicast() {
				continue
			}
			out = append(out, "ws://"+net.JoinHostPort(ipn.IP.String(), strconv.Itoa(port))+nodegw.Path)
		}
	}
	return out
}
