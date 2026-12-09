package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/shortcuts"
)

// 全局热键（portal 交互在 app/shortcuts）。这里定义 Vox 有哪些动作，按下时直接在后端执行（hotkeyAction）：
// 开始翻译用的程序、麦克风、语种、输出开关都在后端存的设置里（settings.go），所以主窗口关掉（隐藏）了也照样能用。
// 不预设按键组合：第一次启用时桌面弹对话框让用户自己选，之后桌面记住，每次启动静默重新绑定。

const appID = "io.github.w23x0.vox" // 和单实例锁、.desktop 文件名一致

// 动作清单。ID 一旦发布就别改：桌面按 ID 记用户选的按键，改了等于让用户重新绑一遍。
var hotkeyActions = []shortcuts.Shortcut{
	{ID: "toggle-listen", Description: "开始 / 停止「听懂别人」"},
	{ID: "toggle-speak", Description: "开始 / 停止「让别人听懂我」（译音送进虚拟麦克风）"},
	{ID: "toggle-overlay", Description: "显示 / 隐藏悬浮字幕"},
}

const eventHotkeys = "hotkeys" // 支持情况或绑定变了

func init() {
	application.RegisterEvent[HotkeyStatus](eventHotkeys)
}

// HotkeyStatus 是给设置页看的全部状态。
type HotkeyStatus struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason"` // 不支持时给用户看的一句话
	Enabled   bool   `json:"enabled"`
	// CanConfigure：能在 App 里点按钮让桌面弹出改键对话框（portal GlobalShortcuts 版本 ≥ 2）。
	// 不能时只能去系统设置里改。
	CanConfigure bool `json:"canConfigure"`
	// Shortcuts 是全部动作；Trigger 为空表示没绑按键。没启用时 Trigger 全空。
	Shortcuts []shortcuts.Shortcut `json:"shortcuts"`
}

type hotkeyState struct {
	ready chan struct{} // 探测完成后关闭（探测在后台做，不拖慢启动）

	mu      sync.Mutex
	portal  *shortcuts.Portal // nil = 不支持
	reason  string
	enabled bool
	binding bool // 正在等桌面的绑定对话框
	bound   []shortcuts.Shortcut
}

// startHotkeys 在后台探测 portal。任何失败都只记日志、设置页显示「不支持」，不影响启动。
func (s *VoxService) startHotkeys() {
	s.hk.ready = make(chan struct{})
	go func() {
		defer close(s.hk.ready)
		p, err := s.openPortal()
		s.hk.mu.Lock()
		defer s.hk.mu.Unlock()
		if err != nil {
			log.Printf("全局热键不可用：%v", err)
			s.hk.reason = "当前桌面不支持全局热键"
			return
		}
		s.hk.portal = p
	}()
}

func (s *VoxService) openPortal() (*shortcuts.Portal, error) {
	return shortcuts.Open(shortcuts.Options{
		AppID: appID,
		OnEvent: func(e shortcuts.Event) {
			if e.Pressed { // 目前的动作都只在按下时触发（松开要桌面支持才有）
				go s.hotkeyAction(e.ID) // 开始 / 停止要等音频和会话，别卡住 portal 的回调
			}
		},
		OnChanged: func(list []shortcuts.Shortcut) {
			s.hk.mu.Lock()
			if s.hk.enabled {
				s.hk.bound = list
			}
			st := s.hotkeyStatusLocked()
			s.hk.mu.Unlock()
			s.app.Event.Emit(eventHotkeys, st)
		},
		OnReset: func() {
			// portal 重启：旧会话作废。桌面记得按键，重新绑一次一般不弹框。
			log.Printf("portal 服务重启，重新绑定全局热键")
			s.hk.mu.Lock()
			was := s.hk.enabled
			s.hk.enabled = false
			s.hk.mu.Unlock()
			if was {
				go func() {
					if _, err := s.enableHotkeys(); err != nil {
						log.Printf("重新绑定全局热键失败：%v", err)
					}
				}()
			}
		},
	})
}

func (s *VoxService) waitHotkeys() {
	if s.hk.ready != nil {
		<-s.hk.ready
	}
}

// HotkeyStatus 返回全局热键的支持情况和当前绑定。
func (s *VoxService) HotkeyStatus() HotkeyStatus {
	s.waitHotkeys()
	s.hk.mu.Lock()
	defer s.hk.mu.Unlock()
	return s.hotkeyStatusLocked()
}

func (s *VoxService) hotkeyStatusLocked() HotkeyStatus {
	st := HotkeyStatus{Supported: s.hk.portal != nil, Reason: s.hk.reason, Enabled: s.hk.enabled}
	if !st.Supported {
		if st.Reason == "" {
			st.Reason = "当前桌面不支持全局热键"
		}
		return st
	}
	st.CanConfigure = s.hk.portal.CanConfigure()
	trig := map[string]string{}
	for _, b := range s.hk.bound {
		trig[b.ID] = b.Trigger
	}
	for _, a := range hotkeyActions {
		a.Trigger = trig[a.ID]
		st.Shortcuts = append(st.Shortcuts, a)
	}
	return st
}

// EnableHotkeys 向桌面声明动作并开始接收按键（设置页的「启用」）。第一次会弹出桌面的绑定对话框（用户在里面选键），
// 调用一直等到用户关掉对话框；之后桌面记得选择，再调一般立即返回。结果记进设置：成功下次启动自动重新绑定，失败就不再自动绑。
func (s *VoxService) EnableHotkeys() (HotkeyStatus, error) {
	st, err := s.enableHotkeys()
	if serr := s.updateSettings(func(set *AppSettings) { set.Hotkeys = err == nil }); err == nil && serr != nil {
		log.Printf("全局热键：%v", serr)
	}
	return st, err
}

// restoreHotkeys 在启动时调：上次启用过就重新绑定。桌面不支持时不动设置（换个桌面再启动还会试），
// 支持但绑不上时和设置页点「启用」失败一样，不再自动绑。
func (s *VoxService) restoreHotkeys() {
	if st := s.HotkeyStatus(); !st.Supported || st.Enabled {
		return
	}
	if _, err := s.EnableHotkeys(); err != nil {
		log.Printf("重新绑定全局热键失败：%v", err)
	}
}

func (s *VoxService) enableHotkeys() (HotkeyStatus, error) {
	s.waitHotkeys()
	s.hk.mu.Lock()
	p := s.hk.portal
	switch {
	case p == nil:
		st := s.hotkeyStatusLocked()
		s.hk.mu.Unlock()
		return st, errors.New(st.Reason)
	case s.hk.enabled:
		st := s.hotkeyStatusLocked()
		s.hk.mu.Unlock()
		return st, nil
	case s.hk.binding:
		s.hk.mu.Unlock()
		return HotkeyStatus{}, errors.New("正在等待桌面的热键设置对话框")
	}
	s.hk.binding = true
	s.hk.mu.Unlock()
	defer func() {
		s.hk.mu.Lock()
		s.hk.binding = false
		s.hk.mu.Unlock()
	}()

	// portal 只认有 .desktop 文件的 app id。没有就补一个，再重连让 portal 重新认一次（app id 只能在连接开头报）。
	if p.Registered() != nil {
		wrote, err := ensureDesktopEntry(appID)
		if err != nil {
			log.Printf("写 .desktop 文件失败：%v", err)
		}
		if wrote {
			log.Printf("已写入 %s.desktop（全局热键需要），重新连接 portal", appID)
		}
		if np, err := s.openPortal(); err == nil {
			p.Close()
			p = np
			s.hk.mu.Lock()
			s.hk.portal = p
			s.hk.mu.Unlock()
		}
		if err := p.Registered(); err != nil {
			log.Printf("portal 仍未认出 app id（继续尝试绑定）：%v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute) // 等用户在对话框里操作
	defer cancel()
	list, err := p.Bind(ctx, hotkeyActions, "")
	if err != nil {
		p.Reset() // 会话里绑定失败的话，下次换个新会话再来
	}
	s.hk.mu.Lock()
	defer s.hk.mu.Unlock()
	if err != nil {
		if errors.Is(err, shortcuts.ErrCancelled) {
			return s.hotkeyStatusLocked(), errors.New("已在桌面对话框里取消，全局热键未启用")
		}
		log.Printf("绑定全局热键失败：%v", err)
		return s.hotkeyStatusLocked(), errors.New("绑定全局热键失败：" + err.Error())
	}
	s.hk.enabled, s.hk.bound = true, list
	st := s.hotkeyStatusLocked()
	s.app.Event.Emit(eventHotkeys, st)
	return st, nil
}

// ConfigureHotkeys 请桌面弹出改键对话框（portal 版本 ≥ 2）。改完后经 hotkeys 事件推新的绑定。
func (s *VoxService) ConfigureHotkeys() error {
	s.waitHotkeys()
	s.hk.mu.Lock()
	p, enabled := s.hk.portal, s.hk.enabled
	s.hk.mu.Unlock()
	if p == nil || !enabled {
		return errors.New("请先启用全局热键")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.Configure(ctx, "", "")
}

// DisableHotkeys 停止接收全局热键（关掉 portal 会话）。按键选择仍由桌面保存，再启用时沿用。
func (s *VoxService) DisableHotkeys() HotkeyStatus {
	if err := s.updateSettings(func(set *AppSettings) { set.Hotkeys = false }); err != nil {
		log.Printf("全局热键：%v", err)
	}
	s.waitHotkeys()
	s.hk.mu.Lock()
	p := s.hk.portal
	if !s.hk.enabled {
		p = nil
	}
	s.hk.enabled, s.hk.bound = false, nil
	st := s.hotkeyStatusLocked()
	s.hk.mu.Unlock()
	if p != nil {
		p.Reset() // 不持锁：这是一次 D-Bus 往返，期间 portal 的回调还要拿这把锁
	}
	return st
}

// closeHotkeys 在退出时调用。
func (s *VoxService) closeHotkeys() {
	s.waitHotkeys()
	s.hk.mu.Lock()
	p := s.hk.portal
	s.hk.portal = nil
	s.hk.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// hotkeyAction 执行一个热键动作。开始翻译用后端存的这条流水线的设置，和点主窗口的「开始」一样；
// 开不起来（没填密钥、没选程序……）时原因经状态事件显示在对应面板上，同时写日志（主窗口可能没开着）。
func (s *VoxService) hotkeyAction(id string) {
	switch id {
	case "toggle-listen":
		s.togglePipeline(pipeline.Listen)
	case "toggle-speak":
		s.togglePipeline(pipeline.Speak)
	case "toggle-overlay":
		s.toggleOverlay()
	default:
		log.Printf("未知的热键动作 %q", id)
	}
}

func (s *VoxService) togglePipeline(kind pipeline.Kind) {
	s.mu.Lock()
	p := s.running[kind]
	s.mu.Unlock()
	if p != nil {
		p.Stop()
		return
	}
	cfg := s.settings().Listen
	if kind == pipeline.Speak {
		cfg = s.settings().Speak
	}
	if err := s.Start(cfg); err != nil {
		log.Printf("热键开始翻译（%s）：%v", kind, err)
		s.app.Event.Emit(eventStatus, pipeline.Status{Kind: kind, State: pipeline.StateError, Detail: err.Error()})
	}
}
