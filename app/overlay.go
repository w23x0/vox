package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/captionstyle"
)

// 悬浮字幕窗：一个透明、置顶、鼠标点穿、不抢焦点的窗口，把字幕叠在全屏视频/游戏上面。
// 它只是字幕样式（captionstyle.Style）的一个承载方：外观和显示行为全部由样式数据决定，页面用共享显示引擎按样式画。
//
// 实现方式：复用 Wails 的 webview 窗口（字幕用 HTML/CSS 画，和主窗口同一份前端），
// 在它第一次显示（map）之前用 gtk-layer-shell 把它变成 wlr-layer-shell 的 overlay 层表面。
// Wails 给得出这个时机：窗口以 Hidden 创建时，GtkWindow 已经建好但还没 realize，
// NativeWindow() 能拿到 GtkWindow 指针，第一次 Show() 时才 realize + map。
// 窗口铺满默认输出（避开面板），整块透明、输入区域为空；字幕块的位置、对齐、边距都由页面按样式排，
// 这样它和"整块画布上的网页"（比如 OBS 浏览器源）是同一种排版模型，样式数据在两边含义一致。
// 平台相关的部分（layer-shell 的 cgo 调用）在 overlay_layershell_linux.go，其他平台编进去的是空实现。
//
// 支持范围：带 wlr-layer-shell 协议的 Wayland 桌面——KDE Plasma、Sway、Hyprland、labwc 等。
// GNOME（Mutter 不实现该协议）和 X11 会话不支持，界面里开关置灰，不做任何兜底。

// 推给悬浮窗页面的事件：设置变了就重发一次完整设置。
const eventOverlay = "overlay"

func init() {
	application.RegisterEvent[OverlayConfig](eventOverlay)
}

// OverlayConfig 是悬浮字幕的设置：开关、内容过滤，加一份通用字幕样式。
// 和其他设置一起由后端存（settings.go），启动时后端自己按它打开悬浮窗，不等主窗口。
type OverlayConfig struct {
	Enabled      bool               `json:"enabled"`
	IncludeSpeak bool               `json:"includeSpeak"` // 把麦克风那条流水线（speak）的字幕也显示上来
	Style        captionstyle.Style `json:"style"`
}

// OverlaySupport 告诉界面当前桌面能不能用悬浮字幕；不能时 Reason 是给用户看的一句原因。
type OverlaySupport struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason"`
}

// overlayState 是 VoxService 里悬浮窗相关的状态，单独一把锁：和流水线互不阻塞。
type overlayState struct {
	mu      sync.Mutex
	cfg     OverlayConfig
	support *OverlaySupport // 第一次查询后缓存（探测要做一次 Wayland 往返）
	win     *application.WebviewWindow
	force   bool                // 命令行 -overlay：第一次应用设置时强制打开（只影响本次运行，不写进保存的设置）
	style   *captionstyle.Style // 命令行 -caption-style：第一次应用设置时用这份样式代替保存的样式（同上）
	speak   bool                // 命令行 -replay：第一次应用设置时打开「也显示我说的」，录制里的两路都上屏（同上）
}

// OverlaySupport 返回当前桌面是否支持悬浮字幕。
func (s *VoxService) OverlaySupport() OverlaySupport {
	s.ov.mu.Lock()
	defer s.ov.mu.Unlock()
	return s.overlaySupportLocked()
}

func (s *VoxService) overlaySupportLocked() OverlaySupport {
	if s.ov.support == nil {
		var sup OverlaySupport
		switch application.InvokeSyncWithResult(layerProbe) { // GDK 调用必须在 GTK 主线程
		case layerOK:
			sup = OverlaySupport{Supported: true}
		case layerNotWayland:
			sup.Reason = "当前是 X11 会话，悬浮字幕只支持带 wlr-layer-shell 的 Wayland 桌面（KDE Plasma、Sway、Hyprland 等）"
		case layerNoProtocol:
			if strings.Contains(strings.ToUpper(os.Getenv("XDG_CURRENT_DESKTOP")), "GNOME") {
				sup.Reason = "GNOME 不提供 wlr-layer-shell 协议，悬浮字幕不可用（支持 KDE Plasma、Sway、Hyprland 等）"
			} else {
				sup.Reason = "当前桌面不支持 wlr-layer-shell 协议，悬浮字幕不可用（支持 KDE Plasma、Sway、Hyprland 等）"
			}
		default:
			sup.Reason = "悬浮字幕目前只支持 Linux 上带 wlr-layer-shell 的 Wayland 桌面"
		}
		if !sup.Supported {
			log.Printf("悬浮字幕不可用：%s", sup.Reason)
		}
		s.ov.support = &sup
	}
	return *s.ov.support
}

// DefaultCaptionStyle 返回默认字幕样式，界面「恢复默认」用。
func (s *VoxService) DefaultCaptionStyle() captionstyle.Style { return captionstyle.Default() }

// CaptionPresets 返回显示行为预设，设置页按它列出可选的预设。
func (s *VoxService) CaptionPresets() []captionstyle.Preset { return captionstyle.Presets() }

// OverlayConfig 返回当前生效的设置，悬浮窗页面加载时用。
func (s *VoxService) OverlayConfig() OverlayConfig {
	s.ov.mu.Lock()
	defer s.ov.mu.Unlock()
	return s.ov.cfg
}

// SetOverlay 应用并保存设置，返回实际生效的设置（样式经过校正；不支持时 Enabled 恒为 false）。
// 设置页每改一项调一次；全局热键「显示 / 隐藏悬浮字幕」也走这里。保存的是用户要的设置（样式校正过）。
func (s *VoxService) SetOverlay(cfg OverlayConfig) (OverlayConfig, error) {
	out, err := s.applyOverlay(cfg)
	if serr := s.updateSettings(func(st *AppSettings) { st.Overlay = cfg }); err == nil {
		err = serr
	}
	return out, err
}

// toggleOverlay 是全局热键「显示 / 隐藏悬浮字幕」：等同于在设置页拨开关。当前桌面不支持时什么都不做。
func (s *VoxService) toggleOverlay() {
	if !s.OverlaySupport().Supported {
		return
	}
	cfg := s.OverlayConfig()
	cfg.Enabled = !cfg.Enabled
	if _, err := s.SetOverlay(cfg); err != nil {
		log.Printf("悬浮字幕：%v", err)
	}
}

// applyOverlay 应用设置（不保存），返回实际生效的设置。变化经 overlay 事件推给悬浮窗页面和主窗口。
func (s *VoxService) applyOverlay(cfg OverlayConfig) (OverlayConfig, error) {
	s.ov.mu.Lock()
	defer s.ov.mu.Unlock()
	if s.ov.style != nil {
		cfg.Style, s.ov.style = *s.ov.style, nil
	}
	cfg.Style = cfg.Style.Normalize() // 从没保存过样式时前端传零值，这里换成默认样式
	if s.ov.force {
		cfg.Enabled, s.ov.force = true, false
	}
	if s.ov.speak {
		cfg.IncludeSpeak, s.ov.speak = true, false
	}
	if cfg.Enabled && !s.overlaySupportLocked().Supported {
		cfg.Enabled = false
	}
	s.ov.cfg = cfg
	s.app.Event.Emit(eventOverlay, cfg) // 主窗口的设置页靠它跟上热键的切换
	s.setDisplay(cfg)                   // 样式和「我说的也显示」经字幕总线推给悬浮窗、本机字幕页和插件

	if s.ov.win == nil {
		if !cfg.Enabled {
			return cfg, nil // 从没打开过就不建窗口
		}
		if err := s.createOverlayLocked(); err != nil {
			s.ov.cfg.Enabled = false
			s.app.Event.Emit(eventOverlay, s.ov.cfg)
			return s.ov.cfg, err
		}
	}
	if cfg.Enabled {
		s.ov.win.Show()
	} else {
		s.ov.win.Hide() // 只是 unmap；再次打开时 gtk-layer-shell 会重新建 layer 表面
	}
	return s.ov.cfg, nil
}

// createOverlayLocked 建悬浮窗：先以隐藏状态建出 Wails 窗口，在 map 之前套上 layer-shell。
func (s *VoxService) createOverlayLocked() error {
	w := s.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "overlay",
		Title:            "Vox 字幕",
		Frameless:        true,
		Hidden:           true, // 关键：先不 map，留出初始化 layer-shell 的时机
		BackgroundType:   application.BackgroundTypeTransparent,
		BackgroundColour: application.NewRGBA(0, 0, 0, 0),
		URL:              "/#overlay",
		Linux:            application.LinuxWindow{WebviewGpuPolicy: overlayGPUPolicy()},
	})
	// 应用已在运行时 NewWithOptions 会同步在 GTK 主线程上建好原生窗口，这里一定拿得到。
	ptr := w.NativeWindow()
	if ptr == nil {
		w.Close()
		return errors.New("悬浮窗创建失败")
	}
	var err error
	application.InvokeSync(func() { err = layerAttach(ptr) })
	if err != nil {
		w.Close()
		return err
	}
	s.ov.win = w
	return nil
}

// overlayGPUPolicy 决定悬浮窗 webview 用不用硬件加速合成。
//
// 有显卡时用（默认）：合成交给 GPU。没有显卡时（没有 /dev/dri/renderD* 渲染节点）WebKit 照样走 GL 合成，
// 只是由 Mesa 的软件实现（llvmpipe）在 CPU 上模拟——沙盒 sway 里实测这是大头：跑马灯预设悬浮窗进程吃约 1.6 个核、
// 只有 45 帧左右且常卡顿，perf 显示约 3/4 的时间在 llvmpipe 线程里；关掉加速改走纯 CPU 绘制后稳 60 帧、
// 页面进程约半个核。所以没有显卡时直接关掉。
// 环境变量 VOX_OVERLAY_GPU=always / never 可强制（真机上对比用）。
func overlayGPUPolicy() application.WebviewGpuPolicy {
	switch os.Getenv("VOX_OVERLAY_GPU") {
	case "always":
		return application.WebviewGpuPolicyAlways
	case "never":
		return application.WebviewGpuPolicyNever
	}
	if nodes, _ := filepath.Glob("/dev/dri/renderD*"); len(nodes) == 0 {
		log.Printf("没有找到显卡渲染节点，悬浮窗关掉硬件加速合成（软件模拟比纯 CPU 绘制更慢）")
		return application.WebviewGpuPolicyNever
	}
	return application.WebviewGpuPolicyAlways
}
