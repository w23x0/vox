// Package pairing 是桌面外壳里配对的 Core 部分：配对码、配对名单、节点入口、talk 的两端。
//
// 配对本身是插件（plugins/pairing），和 VRChat 等插件平级、默认不启用；插件只做配对和开关，
// 经本机插件接口（app/pluginapi 的 /v1/plugin/pairing/…）向外壳要这里的能力。机器身份、凭证、
// 连接和短期令牌都在这里（App 内嵌的 Core 里），插件进程拿不到机器私钥和任何长期密钥。
//
// 配对：双方互相粘贴对方的配对码（Code / Add）。配对码里有对方的机器身份、可达地址（局域网地址、
// 可选的公网地址、可选的自建牵线节点）和一张对方签的 talk 凭证（不绑机器）。凭证不绑机器是因为出配对码时
// 还不知道谁会来加；真正放行的关是名单：对方的机器身份此刻在本机的配对名单里（握手时对方要证明自己就是
// 这个身份）。所以互加之后即互相允许，移出名单立即断开。
//
// 起点说话、终点看字（gateway/peergw 的 talk）：
//   - 看字（本机是终点 A）：节点入口收到对方节点的 talk，按这个节点的两个允许开关决定能不能替 TA 调
//     （用 TA 的令牌 / 用本机的额度），结果交给 Options.OnTalk（外壳把字幕发进字幕总线）。
//   - 说话（本机是起点 B）：Talk 按对方配对码里的地址连过去（先直连，再经牵线节点打洞），交给 peergw.Speak。
//     连不上就是连不上，不改走别的路。
//
// 节点入口要监听端口，只在有人持有（Hold，插件在跑时一直持有）时打开。
//
// 这个包不依赖 Wails，界面由插件自带的设置页做；多进程联调也直接用它。
package pairing

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
)

// DefaultPort 和开发者文档里 vox -node 的例子一致。
const DefaultPort = 8787

// InviteTTL 是配对码里那张 talk 凭证的有效期。名单才是收回的手段（移出即断），凭证不用很短；
// 到期后本机换一张新的，对方节点要重新粘贴新的配对码。
const InviteTTL = 365 * 24 * time.Hour

// codePrefix 是配对码的开头，一眼认得出、也防止把别的东西粘进来。
const codePrefix = "vox-pair1:"

// Friend 是配对名单里的一个节点（一台机器）。
type Friend struct {
	ID    string    `json:"id"` // 对方的机器身份
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
	// Addrs 是对方的可达地址（ws(s)://…/v1/node），Rendezvous 是对方挂的牵线节点；都来自对方的配对码。
	Addrs      []string `json:"addrs,omitempty"`
	Rendezvous string   `json:"rendezvous,omitempty"`
	// Invite 是对方签给本机的 talk 凭证（来自对方的配对码），本机对 TA 说话时出示。
	Invite string `json:"invite"`
	// AllowToken：允许 TA 把语音交给本机，本机用 TA 签的短期令牌替 TA 调（TA 出钱）。
	AllowToken bool `json:"allow_token,omitempty"`
	// AllowOwn：允许本机用自己的额度替 TA 调（本机出钱）。只在 TA 给不了令牌时才会用到。
	AllowOwn bool `json:"allow_own,omitempty"`
}

// Settings 是要存盘的设置（App 把它并进 app-api.json）。
type Settings struct {
	Port int `json:"pair_port,omitempty"` // 节点入口的端口；0 = DefaultPort
	// Public 是可选的公网地址（ws(s)://主机:端口/v1/node，或 主机:端口），写进配对码。
	Public string `json:"pair_public,omitempty"`
	// Rendezvous / RendezvousToken：可选的自建牵线节点（它的 /v1/node/signal 地址）和它的主人签给本机的牵线凭证。
	Rendezvous      string `json:"pair_rendezvous,omitempty"`
	RendezvousToken string `json:"pair_rendezvous_token,omitempty"`
	// Invite 是本机签的、放进配对码里的 talk 凭证。
	Invite  string   `json:"pair_invite,omitempty"`
	Friends []Friend `json:"friends,omitempty"`
}

// Config 是用户能改的连接设置（插件设置页里改）。
type Config struct {
	Port            int    `json:"port"`
	Public          string `json:"public"`
	Rendezvous      string `json:"rendezvous"`
	RendezvousToken string `json:"rendezvous_token,omitempty"` // 只写；读状态时只告诉有没有
}

// Patch 改一个配对的节点：nil 的字段不改。
type Patch struct {
	Name       *string `json:"name,omitempty"`
	AllowToken *bool   `json:"allow_token,omitempty"`
	AllowOwn   *bool   `json:"allow_own,omitempty"`
}

// FriendStatus 是给界面看的一个配对的节点。凭证不给出去。
type FriendStatus struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Added      time.Time `json:"added"`
	Addrs      []string  `json:"addrs"`
	Rendezvous string    `json:"rendezvous,omitempty"`
	AllowToken bool      `json:"allow_token"`
	AllowOwn   bool      `json:"allow_own"`
	// Listening：TA 正在对本机说话（本机看字）的连接数；Speaking：本机正在对 TA 说话。
	Listening int  `json:"listening"`
	Speaking  bool `json:"speaking"`
	// Route 是本机对 TA 说话这一路选的走法（peergw.Decision 的说法）；没在说话时为空。
	Route string `json:"route,omitempty"`
	// Expired：对方给的凭证过期了，要对方重新给配对码。
	Expired bool `json:"expired,omitempty"`
}

// Status 是配对的全部状态。
type Status struct {
	Available bool   `json:"available"` // 读到了机器身份才能用
	ID        string `json:"id"`        // 本机的机器身份
	Code      string `json:"code"`      // 本机的配对码
	// Open：有人持有节点入口（插件在跑）；Listening：真的在听；Error：开不起来的原因。
	Open       bool           `json:"open"`
	Listening  bool           `json:"listening"`
	Error      string         `json:"error,omitempty"`
	Config     Config         `json:"config"`
	HasRVToken bool           `json:"has_rendezvous_token"`
	Registered bool           `json:"registered"` // 挂上了牵线节点
	RVError    string         `json:"rendezvous_error,omitempty"`
	Addrs      []string       `json:"addrs"` // 写进配对码的地址
	Friends    []FriendStatus `json:"friends"`
}

// Options 配置 Host。
type Options struct {
	// Identity 是本机的机器身份。nil 时配对不可用。
	Identity *stream.Identity
	// Revocations 是撤销名单文件，和 vox 命令行共用（vox token revoke 写的同一个）。
	Revocations string
	// Tenant 每次调用现取租户：App 换密钥会重建租户。
	Tenant   func() (*engine.Tenant, error)
	Settings Settings
	// Save 把设置存盘；改设置时先存再生效，存不下就不改。
	Save func(Settings) error
	// Name 是写进配对码的本机名字（对方加的时候默认用它）。
	Name string
	// Target 返回看字时要的语种（target_language）；nil 或空 = 模型默认。
	Target func() string
	// OwnProfile 返回允许用本机额度替对方节点调时用哪个模型（profile 名）；空 = 本机没有能用的模型。
	OwnProfile func() string
	// OnTalk 在配对的节点开始对本机说话、本机这一侧的会话开好还没 Start 时同步调用（订阅要在这里做）。
	OnTalk func(Friend, *peergw.Talk)
	// OnChange 在状态变了时调用（不持锁）。
	OnChange func()
	RTC      streamrtc.Config
	Log      *slog.Logger
	// Addr 覆盖监听地址（测试用回环地址）；空 = 所有地址上的端口。
	Addr string
}

// Host 管配对名单、节点入口和 talk。所有方法可并发调用。
type Host struct {
	o   Options
	srv *nodegw.Server

	done      chan struct{}
	closeOnce sync.Once

	mu    sync.Mutex
	cfg   Settings
	ent   entry
	in    map[*incoming]struct{}
	out   map[*outgoing]struct{}
	holds int
}

// New 准备好 Host。节点入口要等 Hold 才打开。
func New(o Options) *Host {
	h := &Host{o: o, cfg: o.Settings, done: make(chan struct{}), in: map[*incoming]struct{}{}, out: map[*outgoing]struct{}{}}
	if o.Identity != nil {
		h.srv = &nodegw.Server{TenantFunc: o.Tenant, Identity: o.Identity, Admit: h.admit, Talk: h.serveTalk}
		if o.Revocations != "" {
			h.srv.Revoked = nodegw.NewRevocationFile(o.Revocations).Revoked
			go h.watchRevocations()
		}
	}
	return h
}

func (h *Host) changed() {
	if h.o.OnChange != nil {
		h.o.OnChange()
	}
}

// change 改设置：先存盘，存成了才生效。调用方持有 h.mu。
func (h *Host) change(f func(*Settings) error) error {
	next := h.cfg
	next.Friends = slices.Clone(h.cfg.Friends)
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

func (h *Host) friendLocked(id string) (int, bool) {
	i := slices.IndexFunc(h.cfg.Friends, func(f Friend) bool { return f.ID == id })
	return i, i >= 0
}

// Friend 返回配对名单里的一个节点。
func (h *Host) Friend(id string) (Friend, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i, ok := h.friendLocked(id); ok {
		return h.cfg.Friends[i], true
	}
	return Friend{}, false
}

// code 是配对码里的内容。
type code struct {
	V          int      `json:"v"`
	ID         string   `json:"id"`
	Name       string   `json:"name,omitempty"`
	Addrs      []string `json:"addrs,omitempty"`
	Rendezvous string   `json:"rv,omitempty"`
	Invite     string   `json:"invite"`
}

// inviteLocked 返回放进配对码的凭证；没有或快过期（不到 30 天）就换一张新的并存盘。
func (h *Host) inviteLocked() (string, error) {
	if h.cfg.Invite != "" {
		if tok, err := stream.ParseToken(h.cfg.Invite); err == nil && time.Until(tok.NotAfter()) > 30*24*time.Hour {
			return h.cfg.Invite, nil
		}
	}
	tok, err := stream.Issue(h.o.Identity, stream.NodeAddr(h.o.Identity.PublicKey()), stream.Caveats{
		Rights: stream.RightTalk, NotAfter: time.Now().Add(InviteTTL).Truncate(time.Second),
	})
	if err != nil {
		return "", err
	}
	s := tok.String()
	if err := h.change(func(c *Settings) error { c.Invite = s; return nil }); err != nil {
		return "", err
	}
	return s, nil
}

// Code 返回本机的配对码（发给对方节点，对方粘贴到自己那边的配对插件里）。
func (h *Host) Code() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.codeLocked()
}

func (h *Host) codeLocked() (string, error) {
	if h.o.Identity == nil {
		return "", errNoIdentity
	}
	inv, err := h.inviteLocked()
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(code{V: 1, ID: h.o.Identity.ID(), Name: h.o.Name, Addrs: h.addrsLocked(), Rendezvous: h.cfg.Rendezvous, Invite: inv})
	return codePrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

var errNoIdentity = errors.New("读不到本机的机器身份，配对用不了")

// parseCode 解析并校验对方的配对码：凭证要是对方自己签的、有 talk 权限、没过期。
func parseCode(s string) (code, error) {
	var c code
	s = strings.Join(strings.Fields(s), "") // 粘贴时混进来的换行、空格
	raw, ok := strings.CutPrefix(s, codePrefix)
	if !ok {
		return c, errors.New("这不是 Vox 的配对码（应以 " + codePrefix + " 开头）")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return c, errors.New("配对码不完整，请整段复制")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("配对码格式不对：%v", err)
	}
	if c.V != 1 {
		return c, fmt.Errorf("配对码版本 %d 不认识（对方的 Vox 可能更新）", c.V)
	}
	pub, err := stream.ParseID(c.ID)
	if err != nil {
		return c, errors.New("配对码里的机器身份不对")
	}
	tok, err := stream.ParseToken(c.Invite)
	if err != nil {
		return c, fmt.Errorf("配对码里的凭证不对：%w", err)
	}
	addr := stream.NodeAddr(pub)
	if _, err := tok.Verify(addr, stream.RightTalk, stream.VerifyOptions{}); err != nil {
		return c, fmt.Errorf("配对码里的凭证不能用：%w", err)
	}
	for _, a := range c.Addrs {
		if err := checkWS(a); err != nil {
			return c, fmt.Errorf("配对码里的地址 %q 不对：%w", a, err)
		}
	}
	if c.Rendezvous != "" {
		if err := checkWS(c.Rendezvous); err != nil {
			return c, fmt.Errorf("配对码里的牵线节点 %q 不对：%w", c.Rendezvous, err)
		}
	}
	return c, nil
}

func checkWS(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return errors.New("要是 ws:// 或 wss:// 地址")
	}
	return nil
}

// normPublic 把用户填的公网地址整理成 ws(s)://主机:端口/v1/node。可以只填 主机:端口。
func normPublic(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "ws://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("公网地址不对：%w", err)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = nodegw.Path
	}
	s = u.String()
	if err := checkWS(s); err != nil {
		return "", fmt.Errorf("公网地址%v", err)
	}
	return s, nil
}

// Add 按对方的配对码加配对的节点（name 空 = 用配对码里的名字）。已经在名单里就更新地址和凭证，允许开关不变
// （对方换了网络、凭证到期换了新配对码时这样用）。
func (h *Host) Add(codeText, name string) (Friend, error) {
	c, err := parseCode(codeText)
	if err != nil {
		return Friend{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(c.Name)
	}
	if name == "" {
		name = "节点 " + c.ID[:6]
	}
	h.mu.Lock()
	if h.o.Identity == nil {
		h.mu.Unlock()
		return Friend{}, errNoIdentity
	}
	if c.ID == h.o.Identity.ID() {
		h.mu.Unlock()
		return Friend{}, errors.New("这是本机自己的配对码")
	}
	var f Friend
	err = h.change(func(s *Settings) error {
		if i, ok := h.friendLocked(c.ID); ok {
			s.Friends[i].Addrs, s.Friends[i].Rendezvous, s.Friends[i].Invite = c.Addrs, c.Rendezvous, c.Invite
			f = s.Friends[i]
			return nil
		}
		f = Friend{ID: c.ID, Name: name, Added: time.Now().Truncate(time.Second), Addrs: c.Addrs, Rendezvous: c.Rendezvous, Invite: c.Invite}
		s.Friends = append(s.Friends, f)
		return nil
	})
	h.mu.Unlock()
	if err == nil {
		h.changed()
	}
	return f, err
}

// Remove 移出名单：立即断开 TA 正在对本机说的话，也停掉本机正在对 TA 说的话。
func (h *Host) Remove(id string) error {
	h.mu.Lock()
	i, ok := h.friendLocked(id)
	if !ok {
		h.mu.Unlock()
		return nil
	}
	if err := h.change(func(s *Settings) error { s.Friends = slices.Delete(s.Friends, i, i+1); return nil }); err != nil {
		h.mu.Unlock()
		return err
	}
	var outs []*outgoing
	for o := range h.out {
		if o.friend == id {
			outs = append(outs, o)
		}
	}
	h.mu.Unlock()
	h.recheck() // admit 要拿锁，放锁后再查
	for _, o := range outs {
		o.speaker.Close()
	}
	h.changed()
	return nil
}

// Update 改名字或允许开关。关掉某个允许时，正在按它替 TA 调的连接立即断开。
func (h *Host) Update(id string, p Patch) error {
	h.mu.Lock()
	i, ok := h.friendLocked(id)
	if !ok {
		h.mu.Unlock()
		return errors.New("配对名单里没有这个节点")
	}
	if p.Name != nil && strings.TrimSpace(*p.Name) == "" {
		h.mu.Unlock()
		return errors.New("名字不能空")
	}
	err := h.change(func(s *Settings) error {
		f := &s.Friends[i]
		if p.Name != nil {
			f.Name = strings.TrimSpace(*p.Name)
		}
		if p.AllowToken != nil {
			f.AllowToken = *p.AllowToken
		}
		if p.AllowOwn != nil {
			f.AllowOwn = *p.AllowOwn
		}
		return nil
	})
	var cut []*incoming
	if err == nil {
		f := h.cfg.Friends[i]
		for in := range h.in {
			if in.friend != id {
				continue
			}
			if (in.key == peergw.KeyToken && !f.AllowToken) || (in.key == peergw.KeyOwn && !f.AllowOwn) {
				cut = append(cut, in)
			}
		}
	}
	h.mu.Unlock()
	for _, in := range cut {
		in.cancel(errors.New("对方关掉了替你调模型的允许"))
	}
	if err == nil {
		h.changed()
	}
	return err
}

// Configure 改连接设置（端口、公网地址、牵线节点）。入口开着时按新设置重开（已连上的会话不受影响）。
// RendezvousToken 空 = 不改；要清掉牵线节点就把 Rendezvous 置空（凭证一起清掉）。
func (h *Host) Configure(c Config) error {
	if c.Port != 0 && (c.Port < 1024 || c.Port > 65535) {
		return errors.New("端口要在 1024 到 65535 之间")
	}
	if c.Port == DefaultPort {
		c.Port = 0
	}
	pub, err := normPublic(c.Public)
	if err != nil {
		return err
	}
	rv := strings.TrimSpace(c.Rendezvous)
	if rv != "" {
		if err := checkWS(rv); err != nil {
			return fmt.Errorf("牵线节点地址%v", err)
		}
	}
	rvTok := strings.TrimSpace(c.RendezvousToken)
	if rvTok != "" {
		if _, err := stream.ParseToken(rvTok); err != nil {
			return fmt.Errorf("牵线凭证不对：%w", err)
		}
	}
	h.mu.Lock()
	err = h.change(func(s *Settings) error {
		s.Port, s.Public, s.Rendezvous = c.Port, pub, rv
		switch {
		case rv == "":
			s.RendezvousToken = ""
		case rvTok != "":
			s.RendezvousToken = rvTok
		}
		return nil
	})
	if err == nil && h.holds > 0 {
		h.reopenLocked()
	}
	h.mu.Unlock()
	if err == nil {
		h.changed()
	}
	return err
}

func (h *Host) port() int {
	if h.cfg.Port != 0 {
		return h.cfg.Port
	}
	return DefaultPort
}

// addrsLocked 是写进配对码的地址：本机网卡上的局域网地址，加上用户填的公网地址。
func (h *Host) addrsLocked() []string {
	out := urls(h.port())
	if h.cfg.Public != "" && !slices.Contains(out, h.cfg.Public) {
		out = append(out, h.cfg.Public)
	}
	return out
}

// Status 返回当前状态。
func (h *Host) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := Status{
		Available:  h.o.Identity != nil,
		Open:       h.holds > 0,
		Listening:  h.ent.http != nil,
		Error:      h.ent.err,
		Config:     Config{Port: h.port(), Public: h.cfg.Public, Rendezvous: h.cfg.Rendezvous},
		HasRVToken: h.cfg.RendezvousToken != "",
		Registered: h.ent.registered,
		RVError:    h.ent.rvErr,
		Addrs:      nonNil(h.addrsLocked()),
		Friends:    []FriendStatus{},
	}
	if h.o.Identity != nil {
		st.ID = h.o.Identity.ID()
		if c, err := h.codeLocked(); err == nil {
			st.Code = c
		} else if st.Error == "" {
			st.Error = err.Error()
		}
	}
	now := time.Now()
	for _, f := range h.cfg.Friends {
		fs := FriendStatus{ID: f.ID, Name: f.Name, Added: f.Added, Addrs: nonNil(f.Addrs), Rendezvous: f.Rendezvous, AllowToken: f.AllowToken, AllowOwn: f.AllowOwn}
		if tok, err := stream.ParseToken(f.Invite); err != nil || now.After(tok.NotAfter()) {
			fs.Expired = true
		}
		for in := range h.in {
			if in.friend == f.ID {
				fs.Listening++
			}
		}
		for o := range h.out {
			if o.friend == f.ID {
				fs.Speaking = true
				fs.Route = describe(o.speaker.Decision, f.Name)
			}
		}
		st.Friends = append(st.Friends, fs)
	}
	return st
}

// describe 把选的走法说成「本机调 / 对方名字 调（谁的额度）」。
func describe(d peergw.Decision, name string) string {
	switch {
	case d.Route == peergw.RouteSelf:
		return "本机调"
	case d.Key == peergw.KeyToken:
		return name + " 调（用我的额度）"
	case d.Key == peergw.KeyOwn:
		return name + " 调（用 " + name + " 的额度）"
	}
	return d.Route
}

// Describe 是 describe 给外壳用的版本（流水线面板显示每一路对配对节点输出的走法）。
func Describe(d peergw.Decision, name string) string { return describe(d, name) }

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func itoa(n int) string { return strconv.Itoa(n) }
