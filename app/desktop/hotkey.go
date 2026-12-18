package desktop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/shortcuts"
)

// 全局热键走 xdg-desktop-portal 的 GlobalShortcuts（app/shortcuts）：Vox 声明一个动作「说话」，
// 桌面弹对话框让用户选键（或沿用上次选的），之后按下 / 松开由桌面经 D-Bus 告诉 Vox。
// 按键由桌面保管、桌面授权：Vox 不预设按键，也不绕过 portal 去读键盘设备。
// 绑定成功才算启用，失败（不支持、用户取消、桌面拒绝）如实报出来，不显示成「已启用」。
//
// 两种用法（Settings.HotkeyMode）：按住说话（按下开始、松开结束）和按一下开始、再按一下结束。
// 两种用法下「录音中再按一次」都是结束；区别只在松开：按住说话才管松开。桌面的按键事件有几种不规矩的情况，这里统一处理：
//   - 只发按下、不发松开：按住说话靠「再按一次结束」兜底；
//   - 按住期间重复发按下（自动连发）：见过松开事件之后，没松开之前的按下都当连发丢掉，免得一按就开了又关。
//
// 热键服务本身只管理 portal 绑定和状态；按键优先交给订阅了 hotkey 能力的插件，
// 没有插件订阅时才回退到旧核心的 StartRecording/hotkeyReleased（legacy 兼容）。

// AppID 报给 portal 的程序 ID，也是 .desktop 文件名。
const AppID = "io.github.w23x0.vox"

// hotkeyAction 是唯一的动作。ID 发布后别改：桌面按 ID 记用户选的键。
var hotkeyAction = shortcuts.Shortcut{ID: "dictate", Description: "说话（Vox 语音输入）"}

// HotkeyState 是全局热键的状态。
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

type hotkeys struct {
	core      *Core
	mu        sync.Mutex
	ready     chan struct{} // 探测完成后关闭
	portal    *shortcuts.Portal
	reason    string
	active    bool
	trigger   string
	cancelB   context.CancelFunc // 正在绑定时，用它放弃
	lastError string
	events    chan bool // 按下 / 松开，按顺序处理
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
	if h.ready != nil {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	h.ready = make(chan struct{})
	h.events = make(chan bool, 16)
	go func() {
		var held, sawRelease bool
		for pressed := range h.events {
			if !pressed {
				held, sawRelease = false, true
				if c.plugins == nil || !c.plugins.sendHotkey(false) {
					// Legacy：没有插件订阅热键时沿用旧核心行为。
					c.hotkeyReleased()
				}
				continue
			}
			if held && sawRelease {
				continue // 按住时桌面重复发的「按下」
			}
			held = true
			if c.plugins == nil || !c.plugins.sendHotkey(true) {
				// Legacy：没有插件订阅热键时沿用旧核心行为。
				_ = c.StartRecording(SourceHotkey)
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
		if st, err := c.settings.get(); err == nil && st.Hotkey && p != nil {
			if _, err := h.enable(true); err != nil {
				log.Printf("重新绑定全局热键失败：%v", err)
			}
		}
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
			if e.ID != hotkeyAction.ID {
				return
			}
			select {
			case h.events <- e.Pressed:
			default: // 积压太多（不该发生），丢掉
			}
		},
		OnChanged: func(list []shortcuts.Shortcut) {
			h.mu.Lock()
			if h.active {
				h.trigger = triggerOf(list)
			}
			h.mu.Unlock()
			c.emit("changed", nil)
		},
		OnReset: func() {
			log.Printf("portal 服务重启，重新绑定全局热键")
			h.mu.Lock()
			was := h.active
			h.active, h.trigger = false, ""
			h.mu.Unlock()
			c.emit("changed", nil)
			if was {
				go func() {
					if _, err := h.enable(true); err != nil {
						log.Printf("重新绑定全局热键失败：%v", err)
					}
				}()
			}
		},
	})
}

func triggerOf(list []shortcuts.Shortcut) string {
	for _, s := range list {
		if s.ID == hotkeyAction.ID {
			return s.Trigger
		}
	}
	return ""
}

// status 返回全局热键的状态（不等探测完成）。插件能力和旧核心都读这里。
func (h *hotkeys) status() HotkeyState {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.ready:
	default:
		return HotkeyState{Checking: true}
	}
	st := HotkeyState{Supported: h.portal != nil, Reason: h.reason, Active: h.active, Binding: h.cancelB != nil, Trigger: h.trigger, Error: h.lastError}
	if h.portal != nil {
		st.CanConfigure = h.portal.CanConfigure()
	}
	return st
}

// Hotkey 返回全局热键的状态（不等探测完成）。
// Legacy：旧核心 API 兼容包装；插件能力直接使用热键服务的 status。
func (c *Core) Hotkey() HotkeyState { return c.hk.status() }

// enable 启用（on）或停用全局热键，结果记进设置：成功启用后下次启动自动重新绑定。
// 启用时桌面可能弹对话框让用户选键，这个调用一直等到用户关掉对话框（最多 10 分钟）；
// 等待期间再调用停用会放弃这次绑定。
func (h *hotkeys) enable(on bool) (HotkeyState, error) {
	c := h.core
	if c == nil {
		return h.status(), errors.New("热键服务不可用")
	}
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if ready != nil {
		<-ready
	}
	if !on {
		h.mu.Lock()
		p, was := h.portal, h.active
		if h.cancelB != nil {
			h.cancelB()
		}
		h.active, h.trigger, h.lastError = false, "", ""
		h.mu.Unlock()
		if was && p != nil {
			p.Reset() // 不持锁：一次 D-Bus 往返，期间 portal 的回调还要拿这把锁
		}
		_, err := c.settings.update(func(s *Settings) error { s.Hotkey = false; return nil })
		c.emit("changed", nil)
		return h.status(), err
	}

	h.mu.Lock()
	switch {
	case h.portal == nil:
		reason := h.reason
		h.mu.Unlock()
		return h.status(), errors.New(reason)
	case h.active:
		h.mu.Unlock()
		return h.status(), nil
	case h.cancelB != nil:
		h.mu.Unlock()
		return h.status(), errors.New("正在等桌面的热键对话框，请先在对话框里选好按键")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Minute)
	defer cancel()
	h.cancelB = cancel
	h.lastError = ""
	p := h.portal
	h.mu.Unlock()
	c.emit("changed", nil)
	defer func() {
		h.mu.Lock()
		h.cancelB = nil
		h.mu.Unlock()
		c.emit("changed", nil)
	}()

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

	list, err := p.Bind(ctx, []shortcuts.Shortcut{hotkeyAction}, "")
	if err != nil && c.ctx.Err() != nil {
		return h.status(), errors.New("Vox 正在退出") // 退出打断的不算用户放弃，设置不动
	}
	if err != nil {
		p.Reset() // 绑定失败的会话作废，下次换新会话
		switch {
		case errors.Is(err, shortcuts.ErrCancelled):
			err = errors.New("你在桌面的对话框里取消了，全局热键没有启用")
		case errors.Is(err, context.Canceled):
			err = errors.New("已放弃启用全局热键")
		case errors.Is(err, context.DeadlineExceeded):
			err = errors.New("等了 10 分钟桌面的对话框没有结果，全局热键没有启用")
		default:
			err = fmt.Errorf("桌面没有同意绑定全局热键：%v", err)
		}
		h.mu.Lock()
		h.lastError = err.Error()
		h.mu.Unlock()
		_, _ = c.settings.update(func(s *Settings) error { s.Hotkey = false; return nil })
		return h.status(), err
	}
	h.mu.Lock()
	h.active, h.trigger = true, triggerOf(list)
	h.mu.Unlock()
	if _, err := c.settings.update(func(s *Settings) error { s.Hotkey = true; return nil }); err != nil {
		return h.status(), fmt.Errorf("热键已启用，但没能记进设置（下次启动不会自动启用）：%w", err)
	}
	return h.status(), nil
}

// EnableHotkey 启用（on）或停用全局热键，结果记进设置。
// Legacy：旧核心 API 兼容包装；插件热键能力直接使用热键服务。
func (c *Core) EnableHotkey(on bool) (HotkeyState, error) { return c.hk.enable(on) }

// configure 请桌面弹出改键对话框（portal GlobalShortcuts 版本 ≥ 2）。改完后桌面通知新按键。
func (h *hotkeys) configure() error {
	c := h.core
	if c == nil {
		return errors.New("热键服务不可用")
	}
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if ready != nil {
		<-ready
	}
	h.mu.Lock()
	p, active := h.portal, h.active
	h.mu.Unlock()
	if p == nil || !active {
		return errors.New("请先启用全局热键")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return p.Configure(ctx, "", "")
}

// ConfigureHotkey 请桌面弹出改键对话框。
// Legacy：旧核心 API 兼容包装；插件热键能力直接使用热键服务。
func (c *Core) ConfigureHotkey() error { return c.hk.configure() }

func (c *Core) closeHotkeys() { c.hk.close() }

func (h *hotkeys) close() {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if ready != nil {
		<-ready
	}
	h.mu.Lock()
	p := h.portal
	h.portal = nil
	if h.cancelB != nil {
		h.cancelB()
	}
	events := h.events
	h.events = nil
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
	want := "[Desktop Entry]\nType=Application\nName=Vox\nComment=Vox 语音输入\nExec=" + execLine(c.opts.Exec) +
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
