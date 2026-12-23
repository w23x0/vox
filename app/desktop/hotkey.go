package desktop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/app/shortcuts"
)

// 全局热键走 xdg-desktop-portal 的 GlobalShortcuts（app/shortcuts）。
// 宿主不认识任何具体热键动作：插件订阅自己的动作后，宿主把这些动作一起交给桌面，
// 桌面弹对话框让用户确认 / 选键，之后按下 / 松开经 D-Bus 回来，再按订阅关系转给对应插件。
//
// 桌面记住上次选过的按键；一次 portal 会话只允许绑定一次动作列表，所以插件订阅或启停动作时，
// 宿主按当前启用的动作集合重新建立会话并绑定。插件自己保存“上次启用过”的选项，启动后重新请求启用。
//
// 桌面的按键事件有几种不规矩的情况，这里按动作分别处理：
//   - 只发按下、不发松开：按住说话靠「再按一次结束」兜底；
//   - 按住期间重复发按下（自动连发）：见过松开事件之后，没松开之前的按下都当连发丢掉。

// AppID 报给 portal 的程序 ID，也是 .desktop 文件名。
const AppID = "io.github.w23x0.vox"

// HotkeyState 是一个热键动作的状态。
type HotkeyState struct {
	Supported    bool   `json:"supported"`
	Reason       string `json:"reason,omitempty"` // 不支持的原因
	Checking     bool   `json:"checking"`         // 还在探测 portal
	Active       bool   `json:"active"`           // 已绑定，正在接收按键
	Binding      bool   `json:"binding"`          // 正在等桌面的选键对话框
	Trigger      string `json:"trigger,omitempty"`
	CanConfigure bool   `json:"canConfigure"`    // 能在 Vox 里叫出桌面的改键对话框
	Error        string `json:"error,omitempty"` // 最近一次启用失败的原因
}

type hotkeyAction struct {
	internal    string
	owner       string
	action      string
	description string
	enabled     bool
	active      bool
	trigger     string
	lastError   string
}

// appOwner 是 App 自己的热键用的归属，插件不能叫这个名字。
const appOwner = "vox"

type hotkeyEvent struct {
	internal string
	pressed  bool
}

type hotkeys struct {
	core       *Core
	mu         sync.Mutex
	opMu       sync.Mutex // 串行化重新绑定；一次只和 portal 建立一个会话
	ready      chan struct{}
	portal     *shortcuts.Portal
	reason     string
	actions    map[string]*hotkeyAction
	binding    bool
	bindCancel context.CancelFunc
	bound      []string // 当前 portal 会话绑定的内部动作 ID
	events     chan hotkeyEvent
	closed     bool
}

// Open 打开 portal 的函数，测试里换成连私有总线的。
var openPortal = shortcuts.Open

func (c *Core) startHotkeys() { c.hk.start() }

func (h *hotkeys) start() {
	c := h.core
	if c == nil {
		return
	}
	h.mu.Lock()
	if h.ready != nil || h.closed {
		h.mu.Unlock()
		return
	}
	if h.actions == nil {
		h.actions = map[string]*hotkeyAction{}
	}
	h.ready = make(chan struct{})
	h.events = make(chan hotkeyEvent, 32)
	events := h.events
	h.mu.Unlock()
	go func() {
		type debounce struct{ held, sawRelease bool }
		states := map[string]*debounce{}
		for ev := range events {
			st := states[ev.internal]
			if st == nil {
				st = &debounce{}
				states[ev.internal] = st
			}
			if !ev.pressed {
				st.held, st.sawRelease = false, true
				if c.plugins != nil {
					c.plugins.sendHotkey(ev.internal, false)
				}
				continue
			}
			if st.held && st.sawRelease {
				continue // 按住时桌面重复发的「按下」
			}
			st.held = true
			if ev.internal == screenHotkey {
				c.toggleScreen()
				continue
			}
			if c.plugins != nil {
				c.plugins.sendHotkey(ev.internal, true)
			}
		}
	}()
	go func() {
		p, err := c.openPortal()
		h.mu.Lock()
		if err != nil {
			log.Printf("全局热键不可用：%v", err)
			h.reason = portalReason(err)
		} else {
			h.portal = p
		}
		h.mu.Unlock()
		close(h.ready)
		c.emit("changed", nil)
	}()
}

func portalReason(err error) string {
	msg := err.Error()
	if errors.Is(err, shortcuts.ErrUnsupported) {
		return msg
	}
	return "当前桌面不支持全局热键：" + msg
}

func (c *Core) openPortal() (*shortcuts.Portal, error) {
	h := &c.hk
	return openPortal(shortcuts.Options{
		AppID: AppID,
		OnEvent: func(e shortcuts.Event) {
			h.mu.Lock()
			events := h.events
			_, known := h.actions[e.ID]
			h.mu.Unlock()
			if !known || events == nil {
				return
			}
			select {
			case events <- hotkeyEvent{internal: e.ID, pressed: e.Pressed}:
			default: // 积压太多（不该发生），丢掉
			}
		},
		OnChanged: func(list []shortcuts.Shortcut) {
			h.mu.Lock()
			for _, s := range list {
				if a := h.actions[s.ID]; a != nil && a.active {
					a.trigger = s.Trigger
				}
			}
			h.mu.Unlock()
			c.emit("changed", nil)
		},
		OnReset: func() {
			log.Printf("portal 服务重启，重新绑定全局热键")
			h.mu.Lock()
			had := len(h.bound) > 0
			for _, a := range h.actions {
				a.active, a.trigger = false, ""
			}
			h.bound = nil
			h.mu.Unlock()
			c.emit("changed", nil)
			if had {
				go func() {
					h.opMu.Lock()
					defer h.opMu.Unlock()
					_ = h.syncLocked()
				}()
			}
		},
	})
}

// register 登记一个插件热键动作；同一个插件内动作名不能重复，不同插件的动作按插件标识隔离。
func (h *hotkeys) register(owner, action, description string) (string, error) {
	if !plugin.ID(owner) || !plugin.ID(action) || strings.TrimSpace(description) == "" || !plugin.Label(description, 160) {
		return "", errors.New("热键动作需要有效的标识和说明")
	}
	internal := owner + "/" + action
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.actions == nil {
		h.actions = map[string]*hotkeyAction{}
	}
	if old := h.actions[internal]; old != nil {
		if old.owner != owner {
			return "", errors.New("热键动作已经被占用")
		}
		old.description = description
		return internal, nil
	}
	h.actions[internal] = &hotkeyAction{internal: internal, owner: owner, action: action, description: description}
	return internal, nil
}

// removeOwner 撤销一个插件登记的所有热键动作；正在启用的会异步重新绑定剩下的动作。
func (h *hotkeys) removeOwner(owner string) {
	h.mu.Lock()
	changed := false
	for internal, a := range h.actions {
		if a.owner == owner {
			if a.enabled || a.active {
				changed = true
			}
			delete(h.actions, internal)
		}
	}
	h.mu.Unlock()
	if changed {
		go func() {
			h.opMu.Lock()
			defer h.opMu.Unlock()
			_ = h.syncLocked()
		}()
	}
}

func (h *hotkeys) waitReady() {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if ready == nil {
		h.start()
		h.mu.Lock()
		ready = h.ready
		h.mu.Unlock()
	}
	if ready != nil {
		<-ready
	}
}

// status 返回一个热键动作的状态（不等探测完成）。
func (h *hotkeys) status(internal string) HotkeyState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ready == nil {
		return HotkeyState{Checking: true}
	}
	select {
	case <-h.ready:
	default:
		return HotkeyState{Checking: true}
	}
	st := HotkeyState{Supported: h.portal != nil, Reason: h.reason, Binding: h.binding}
	if h.portal != nil {
		st.CanConfigure = h.portal.CanConfigure()
	}
	if a := h.actions[internal]; a != nil {
		st.Active, st.Trigger, st.Error = a.active, a.trigger, a.lastError
	}
	return st
}

// enable 启用或停用一个热键动作。启用时桌面可能弹对话框选键，调用会一直等到关闭（最多 10 分钟）。
func (h *hotkeys) enable(internal string, on bool) (HotkeyState, error) {
	if !on {
		h.mu.Lock()
		if h.bindCancel != nil && h.binding {
			h.bindCancel()
		}
		if a := h.actions[internal]; a != nil {
			a.enabled = false
		}
		h.mu.Unlock()
	}
	h.waitReady()
	h.opMu.Lock()
	defer h.opMu.Unlock()
	h.mu.Lock()
	a := h.actions[internal]
	if a == nil {
		h.mu.Unlock()
		return HotkeyState{}, errors.New("请先订阅热键")
	}
	if on == a.enabled && (!on || a.active) {
		st := h.statusLocked(internal)
		h.mu.Unlock()
		return st, nil
	}
	a.enabled = on
	if !on {
		a.lastError = ""
	}
	h.mu.Unlock()
	err := h.syncLocked()
	st := h.status(internal)
	if err != nil {
		h.mu.Lock()
		if cur := h.actions[internal]; cur != nil {
			cur.enabled = false
			cur.lastError = err.Error()
		}
		h.mu.Unlock()
		st = h.status(internal)
	}
	return st, err
}

func (h *hotkeys) statusLocked(internal string) HotkeyState {
	st := HotkeyState{Supported: h.portal != nil, Reason: h.reason, Binding: h.binding}
	if h.portal != nil {
		st.CanConfigure = h.portal.CanConfigure()
	}
	if a := h.actions[internal]; a != nil {
		st.Active, st.Trigger, st.Error = a.active, a.trigger, a.lastError
	}
	return st
}

// syncLocked 按当前启用的动作集合重新绑定 portal。调用方持有 h.opMu。
func (h *hotkeys) syncLocked() error {
	c := h.core
	if c == nil {
		return errors.New("热键服务不可用")
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("Vox 正在退出")
	}
	var desired []*hotkeyAction
	for _, a := range h.actions {
		if a.enabled {
			cp := *a
			desired = append(desired, &cp)
		}
	}
	p := h.portal
	bound := slices.Clone(h.bound)
	h.mu.Unlock()
	slices.SortFunc(desired, func(a, b *hotkeyAction) int { return strings.Compare(a.internal, b.internal) })
	ids := make([]string, len(desired))
	for i, a := range desired {
		ids[i] = a.internal
	}
	if slices.Equal(bound, ids) && len(ids) > 0 {
		return nil // 已经是这一组；动作状态在 portal 会话里有效
	}
	if len(ids) == 0 {
		if p != nil {
			p.Reset()
		}
		h.mu.Lock()
		for _, a := range h.actions {
			a.active, a.trigger = false, ""
		}
		h.bound = nil
		h.mu.Unlock()
		c.emit("changed", nil)
		return nil
	}
	if p == nil {
		h.mu.Lock()
		reason := h.reason
		h.mu.Unlock()
		if reason == "" {
			reason = "当前桌面不支持全局热键"
		}
		return errors.New(reason)
	}
	// portal 只认有同名 .desktop 文件的 app id。没有就补一个，再重连让 portal 重新认（app id 只能在连接开头报）。
	if p.Registered() != nil {
		if wrote, err := c.ensureDesktopEntry(); err != nil {
			log.Printf("写 .desktop 文件失败：%v", err)
		} else if wrote {
			if np, err := c.openPortal(); err == nil {
				p.Close()
				p = np
				h.mu.Lock()
				h.portal = p
				h.mu.Unlock()
			}
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Minute)
	h.mu.Lock()
	h.binding = true
	h.bindCancel = cancel
	h.mu.Unlock()
	defer func() {
		cancel()
		h.mu.Lock()
		h.binding = false
		h.bindCancel = nil
		h.mu.Unlock()
		c.emit("changed", nil)
	}()
	p.Reset()
	list := make([]shortcuts.Shortcut, len(desired))
	for i, a := range desired {
		list[i] = shortcuts.Shortcut{ID: a.internal, Description: a.description}
	}
	got, err := p.Bind(ctx, list, "")
	if err != nil {
		p.Reset()
		var bindErr error
		if c.ctx.Err() != nil {
			bindErr = errors.New("Vox 正在退出")
		} else {
			switch {
			case errors.Is(err, shortcuts.ErrCancelled):
				bindErr = errors.New("你在桌面的对话框里取消了，全局热键没有启用")
			case errors.Is(err, context.Canceled):
				bindErr = errors.New("已放弃启用全局热键")
			case errors.Is(err, context.DeadlineExceeded):
				bindErr = errors.New("等了 10 分钟桌面的对话框没有结果，全局热键没有启用")
			default:
				bindErr = fmt.Errorf("桌面没有同意绑定全局热键：%v", err)
			}
		}
		h.mu.Lock()
		for _, a := range h.actions {
			if a.enabled {
				a.active, a.trigger, a.lastError = false, "", bindErr.Error()
				if c.ctx.Err() == nil {
					a.enabled = false
				}
			}
		}
		h.bound = nil
		h.mu.Unlock()
		c.emit("changed", nil)
		return bindErr
	}
	triggers := map[string]string{}
	for _, s := range got {
		triggers[s.ID] = s.Trigger
	}
	h.mu.Lock()
	for _, a := range h.actions {
		a.active, a.trigger = false, ""
		a.lastError = ""
	}
	for _, d := range desired {
		if a := h.actions[d.internal]; a != nil {
			a.active, a.trigger, a.lastError = true, triggers[d.internal], ""
		}
	}
	h.bound = ids
	h.mu.Unlock()
	return nil
}

// configure 请桌面弹出改键对话框（portal GlobalShortcuts 版本 ≥ 2）。
func (h *hotkeys) configure(internal string) error {
	c := h.core
	if c == nil {
		return errors.New("热键服务不可用")
	}
	h.waitReady()
	h.mu.Lock()
	a := h.actions[internal]
	p := h.portal
	active := a != nil && a.active
	h.mu.Unlock()
	if p == nil || !active {
		return errors.New("请先启用全局热键")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return p.Configure(ctx, "", "")
}

func (c *Core) closeHotkeys() { c.hk.close() }

func (h *hotkeys) close() {
	h.mu.Lock()
	ready := h.ready
	events := h.events
	h.events = nil
	h.mu.Unlock()
	if ready != nil {
		<-ready
	}
	h.mu.Lock()
	h.closed = true
	p := h.portal
	h.portal = nil
	for _, a := range h.actions {
		a.active, a.trigger = false, ""
	}
	h.bound = nil
	if h.bindCancel != nil {
		h.bindCancel()
	}
	h.mu.Unlock()
	if p != nil {
		p.Close()
	}
	if events != nil {
		close(events)
	}
}

// 全局热键要求程序有 .desktop 文件。系统里还没有时，往 $XDG_DATA_HOME/applications 写一个最小的（只在用户启用热键时写），
// 指向宿主程序。只写 / 改带 X-Vox-Generated 标记的文件；系统或用户自己装的同名文件一律不碰。
const generatedMark = "X-Vox-Generated=true"

func (c *Core) ensureDesktopEntry() (bool, error) {
	name := AppID + ".desktop"
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		data = filepath.Join(home, ".local", "share")
	}
	own := filepath.Join(data, "applications", name)
	dirs := os.Getenv("XDG_DATA_DIRS")
	if dirs == "" {
		dirs = "/usr/local/share:/usr/share"
	}
	for _, d := range strings.Split(dirs, ":") {
		if d != "" && filepath.Join(d, "applications", name) != own {
			if _, err := os.Stat(filepath.Join(d, "applications", name)); err == nil {
				return false, nil // 装好的包自带了
			}
		}
	}
	want := "[Desktop Entry]\nType=Application\nName=Vox\nComment=Vox 插件的全局热键\nExec=" + execLine(c.opts.Exec) +
		"\nTerminal=false\nCategories=Utility;\n" + generatedMark + "\n"
	if old, err := os.ReadFile(own); err == nil {
		if !strings.Contains(string(old), generatedMark) || string(old) == want {
			return false, nil
		}
	}
	if len(c.opts.Exec) == 0 || c.opts.Exec[0] == "" {
		return false, errors.New("注册全局热键需要已有的 .desktop 文件或宿主启动命令")
	}
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(own, []byte(want), 0o644)
}
