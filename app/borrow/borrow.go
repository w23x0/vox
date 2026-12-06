// Package borrow 管桌面 App 借来的机器：别的电脑（朋友的 App、自己的另一台电脑、常开节点）签给本机的凭证 + 地址。
//
// App 只做录入、存盘和展示：每台机器上有哪些模型由内核问来（drivers/node.List），借来的模型怎么和本机的
// 同名模型合成路线、这次在哪台机器上调，由内核定（drivers/node.Merge 和开会话时的选路）。
//
// 这个包不依赖 Wails，多进程联调直接用它。
package borrow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	nodedrv "github.com/w23x0/Vox/drivers/node"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// Entry 是借来的一台机器（存盘的样子）。
type Entry struct {
	Name      string    `json:"name"`
	ID        string    `json:"id"` // 对方的机器身份，从凭证里取
	Added     time.Time `json:"added"`
	Refreshed time.Time `json:"refreshed"` // 上次问到对方模型列表的时间
	// Send 是「把我说的话送过去」：本机说话时，字也推到这台机器上显示。对方要在它的名单里允许本机送字，
	// 签给本机的凭证才带送字权限。
	Send bool `json:"send,omitempty"`
	nodedrv.Machine
}

// Status 是给界面看的一台机器。凭证不给前端。
type Status struct {
	Name      string    `json:"name"`
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Mine      bool      `json:"mine"`
	Models    []string  `json:"models"` // 对方借给本机的模型名
	Refreshed time.Time `json:"refreshed"`
	Expires   time.Time `json:"expires,omitzero"` // 凭证到期时间（读不出时为零）
	Expired   bool      `json:"expired"`
	Send      bool      `json:"send"`
	// CanDeliver：对方签的凭证带送字权限。对方的开关关着时照样会被拒（凭证里看不出开关）。
	CanDeliver bool `json:"canDeliver"`
}

type file struct {
	Machines []Entry `json:"machines"`
}

// Store 是存盘的名单（$XDG_CONFIG_HOME/vox/app-borrow.json，权限 0600）。凭证绑定本机，别人拿到用不了，
// 但它决定能用谁的额度，所以存后端不存前端。所有方法可并发调用。
type Store struct {
	path string
	mu   sync.Mutex
	list []Entry
}

// DefaultPath 是名单文件的默认位置。
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "app-borrow.json"), nil
}

// Load 读名单；文件不存在时是空名单。
func Load(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s 内容损坏：%w", path, err)
	}
	s.list = f.Machines
	return s, nil
}

func (s *Store) saveLocked(list []Entry) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(file{Machines: list}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.list = list
	return nil
}

// Machines 是交给内核的配置（drivers/node.Merge 的输入）。凭证坏掉的条目跳过（Merge 会拒绝整个名单）。
func (s *Store) Machines() []nodedrv.Machine {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]nodedrv.Machine, 0, len(s.list))
	for _, e := range s.list {
		if _, err := nodedrv.TokenNode(e.Token); err == nil {
			out = append(out, e.Machine)
		}
	}
	return out
}

// Name 返回给这台机器起的名字；不在名单里返回空。
func (s *Store) Name(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if e.ID == id {
			return e.Name
		}
	}
	return ""
}

// Get 按机器身份取一条。
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}

// Status 列出名单。
func (s *Store) Status() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Status, 0, len(s.list))
	now := time.Now()
	for _, e := range s.list {
		st := Status{Name: e.Name, ID: e.ID, URL: e.URL, Mine: e.Mine, Refreshed: e.Refreshed, Models: []string{}, Send: e.Send}
		for _, p := range e.Profiles {
			st.Models = append(st.Models, p.Name)
		}
		if tok, err := stream.ParseToken(e.Token); err == nil {
			if exp := tok.NotAfter(); exp.Unix() > 0 {
				st.Expires, st.Expired = exp, now.After(exp)
			}
			st.CanDeliver = tok.Rights()&stream.RightDeliver != 0
		}
		out = append(out, st)
	}
	return out
}

// Receivers 是本机说话时字还要送到的机器（勾了「把我说的话送过去」、凭证带送字权限的那些），
// 交给 drivers/node.NewReceiver。names 和它一一对应，给面板显示。
func (s *Store) Receivers() (cfgs []nodedrv.ReceiverConfig, names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.list {
		if !e.Send {
			continue
		}
		tok, err := stream.ParseToken(e.Token)
		if err != nil || tok.Rights()&stream.RightDeliver == 0 {
			continue
		}
		cfgs = append(cfgs, nodedrv.ReceiverConfig{URL: e.URL, Token: e.Token, Identity: e.Identity})
		names = append(names, e.Name)
	}
	return cfgs, names
}

// SetSend 打开或关闭「把我说的话送过去」。先存盘再生效。
func (s *Store) SetSend(id string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.list, func(x Entry) bool { return x.ID == id })
	if i < 0 {
		return errors.New("名单里没有这台电脑")
	}
	list := slices.Clone(s.list)
	list[i].Send = on
	return s.saveLocked(list)
}

// Put 加一条，或替换同一台机器的那条（保留最初加入的时间和「把我说的话送过去」）。先存盘再生效。
func (s *Store) Put(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := slices.Clone(s.list)
	if i := slices.IndexFunc(list, func(x Entry) bool { return x.ID == e.ID }); i >= 0 {
		e.Added, e.Send = list[i].Added, list[i].Send
		list[i] = e
	} else {
		list = append(list, e)
	}
	return s.saveLocked(list)
}

// Remove 删掉一条（不在名单里什么都不做）。
func (s *Store) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.list, func(x Entry) bool { return x.ID == id })
	if i < 0 {
		return nil
	}
	return s.saveLocked(slices.Delete(slices.Clone(s.list), i, i+1))
}

// Request 是界面填的一台机器。
type Request struct {
	Name  string `json:"name"`
	Addr  string `json:"addr"`  // 对方「接口」页列出的地址之一，可以只写 IP:端口
	Token string `json:"token"` // 对方「复制凭证」给你的那串
	Mine  bool   `json:"mine"`  // 是自己的另一台电脑
}

// DiscoverTimeout 是问对方模型列表的上限。
const DiscoverTimeout = 10 * time.Second

// Discover 检查填的内容，连上对方问它借给本机哪些模型，返回可以存盘的一条。self 是本机身份（凭证要签给它）；
// identityPath 是它的文件（空 = 内核默认位置），交给 node driver 用。
func Discover(ctx context.Context, r Request, self *stream.Identity, identityPath string) (Entry, error) {
	r.Name, r.Token = strings.TrimSpace(r.Name), strings.TrimSpace(r.Token)
	if r.Name == "" {
		return Entry{}, errors.New("请给这台电脑起个名字，面板上会用它显示是谁在调模型")
	}
	if self == nil {
		return Entry{}, errors.New("读不到本机的机器身份，没法用别人签的凭证")
	}
	url, err := nodedrv.NormalizeURL(r.Addr)
	if err != nil {
		return Entry{}, err
	}
	id, err := nodedrv.TokenNode(r.Token)
	if err != nil {
		return Entry{}, err
	}
	if id == self.ID() {
		return Entry{}, errors.New("这是本机自己签的凭证，本机的模型本来就能用")
	}
	ctx, cancel := context.WithTimeout(ctx, DiscoverTimeout)
	defer cancel()
	ps, err := nodedrv.List(ctx, url, r.Token, self)
	if err != nil {
		return Entry{}, explain(err, url)
	}
	if len(ps) == 0 && !delivers(r.Token) {
		return Entry{}, errors.New("连上了，但对方没有能借给你的模型（对方可能还没填任何厂商的密钥）")
	}
	now := time.Now()
	return Entry{Name: r.Name, ID: id, Added: now, Refreshed: now, Machine: nodedrv.Machine{
		URL: url, Token: r.Token, Mine: r.Mine, Profiles: ps, Identity: identityPath,
	}}, nil
}

// delivers：凭证带送字权限。对方没有模型可借时，这台机器照样可以收本机推过去的字。
func delivers(token string) bool {
	tok, err := stream.ParseToken(strings.TrimSpace(token))
	return err == nil && tok.Rights()&stream.RightDeliver != 0
}

// explain 把连接和凭证错误翻成主人看得懂的话。
func explain(err error, url string) error {
	switch {
	case errors.Is(err, stream.ErrHolder) || errors.Is(err, stream.ErrHolderMissing):
		return fmt.Errorf("这张凭证不是签给本机的，请把本机身份发给对方重新签：%w", err)
	case errors.Is(err, stream.ErrExpired):
		return fmt.Errorf("凭证已过期，请对方重新签发：%w", err)
	case errors.Is(err, stream.ErrRevoked):
		return fmt.Errorf("凭证已被对方撤销：%w", err)
	case errors.Is(err, stream.ErrWrongStream):
		return fmt.Errorf("连上的不是签这张凭证的那台电脑，检查地址：%w", err)
	case errors.Is(err, vnode.ErrDenied):
		return fmt.Errorf("对方没让本机借用（不在对方的名单里）：%w", err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("连不上 %s（超时）：对方的「让别的电脑借用」打开了吗？不在一个网络时对方要转发端口", url)
	}
	var re *vnode.RemoteError
	if errors.As(err, &re) {
		return fmt.Errorf("对方拒绝了：%w", err)
	}
	return fmt.Errorf("连不上 %s：%w", url, err)
}
