package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/w23x0/Vox/app/captionstyle"
	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/app/pipeline"
)

// App 的界面和功能设置由后端存，前端通过绑定读写。存在 $XDG_CONFIG_HOME/vox/app-settings.json（权限 0600），
// 和接口设置（app-api.json）放在一起。启动时后端自己读出来并应用（悬浮字幕、全局热键、启用了的插件），
// 不等主窗口：关掉主窗口后这些照常工作，热键也直接在后端开始 / 停止翻译。
//
// 以前设置存在主窗口的 localStorage（键 vox.settings）。没有设置文件时，主窗口第一次加载会把它交给
// LoadSettings 迁移一次，之后以设置文件为准。

// AppSettings 是存到磁盘上的全部设置。密钥不在这里（在 app-keys.json，见 secret.go），接口设置也不在这里（app-api.json）。
type AppSettings struct {
	// Listen / Speak 是两条流水线开始时用的设置（程序 / 麦克风、语种、模型、输出开关），热键开始翻译也用它。
	Listen  pipeline.Config `json:"listen"`
	Speak   pipeline.Config `json:"speak"`
	Overlay OverlayConfig   `json:"overlay"`
	// VRChat 只用来读老设置：VRChat 拆成插件之前存在这里，读到就搬进 Plugins["vrchat"]（见 fix），不再写回。
	VRChat *LegacyVRChat `json:"vrchat,omitempty"`
	// Hotkeys：用户启用过全局热键。启动时自动重新绑定（桌面记得按键，一般不再弹框）。
	Hotkeys bool `json:"hotkeys"`
	// Plugins 是各个独立插件启用没有、填的设置（按插件 id，见 plugins.go）。
	Plugins map[string]PluginSettings `json:"plugins,omitempty"`
}

func defaultSettings() AppSettings {
	return AppSettings{
		Listen:  pipeline.Config{Kind: pipeline.Listen, Source: "auto", Target: "zh", Captions: true, Audio: true},
		Speak:   pipeline.Config{Kind: pipeline.Speak, Source: "auto", Target: "en", Captions: true, Audio: true},
		Overlay: OverlayConfig{Style: captionstyle.Default()},
	}
}

// LegacyVRChat 是 VRChat 还写在外壳里时的设置。
type LegacyVRChat struct {
	Enabled bool   `json:"enabled"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Speak   bool   `json:"speak"`
	Listen  bool   `json:"listen"`
}

// vrchatPluginID 是随 App 附带的 VRChat 插件（plugins/vrchat）的 id，设置项见它的 plugin.json。
const vrchatPluginID = "vrchat"

// plugin 把老设置换成 VRChat 插件的设置（开关原样保留）。
func (l LegacyVRChat) plugin() PluginSettings {
	host := strings.TrimSpace(l.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := l.Port
	if port == 0 {
		port = 9000
	}
	return PluginSettings{Enabled: l.Enabled, Values: map[string]any{"host": host, "port": float64(port), "speak": l.Speak, "listen": l.Listen}}
}

// fix 补齐 / 校正读进来的设置：流水线的 Kind 固定，样式缺字段时取默认值，
// 旧版预设的模型名换成对应的内置渠道模型（见 channel.MigrateModel）。
func (st *AppSettings) fix() {
	st.Listen.Kind, st.Speak.Kind = pipeline.Listen, pipeline.Speak
	st.Listen.Model, st.Speak.Model = channel.MigrateModel(st.Listen.Model), channel.MigrateModel(st.Speak.Model)
	st.Listen.Mic, st.Speak.Program = "", ""
	st.Overlay.Style = st.Overlay.Style.Normalize()
	if st.VRChat != nil {
		if _, ok := st.Plugins[vrchatPluginID]; !ok {
			st.Plugins = withPlugin(st.Plugins, vrchatPluginID, st.VRChat.plugin())
		}
		st.VRChat = nil
	}
}

type settingsState struct {
	mu    sync.Mutex
	path  string // 空 = 找不到配置目录，设置只在内存里
	cur   AppSettings
	fresh bool // 启动时还没有设置文件：等主窗口交来旧的 localStorage 设置迁移
}

func settingsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "app-settings.json"), nil
}

// loadSettingsFile 读设置文件。文件不存在时返回默认设置和 fresh=true。
// 先填默认值再解码：老文件缺的字段（以后新加的设置）取默认值。
func loadSettingsFile(path string) (st AppSettings, fresh bool, err error) {
	st = defaultSettings()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, true, nil
	}
	if err != nil {
		return st, false, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return defaultSettings(), false, fmt.Errorf("%s 内容损坏：%w", path, err)
	}
	legacy := st.VRChat != nil
	st.fix()
	if legacy { // VRChat 的老设置已搬进插件设置：马上写回，老字段从文件里去掉
		if err := saveSettingsFile(path, st); err != nil {
			log.Printf("设置：VRChat 设置迁到插件后写回失败：%v", err)
		} else {
			log.Printf("设置：VRChat 聊天框的设置已迁到 VRChat 插件")
		}
	}
	return st, false, nil
}

func saveSettingsFile(path string, st AppSettings) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadSettings 在启动时读设置（ServiceStartup 里调，不碰窗口）。读不出来时用默认设置，原因写日志；
// 文件损坏时不当作「第一次启动」，免得拿旧的 localStorage 覆盖掉。
func (s *VoxService) loadSettings() {
	st := &s.set
	st.mu.Lock()
	defer st.mu.Unlock()
	p, err := settingsPath()
	if err != nil {
		log.Printf("设置：找不到配置目录，设置只在本次运行有效：%v", err)
		st.cur = defaultSettings()
		return
	}
	st.path = p
	st.cur, st.fresh, err = loadSettingsFile(p)
	if err != nil {
		log.Printf("设置：%v；先用默认设置，改动设置时会覆盖这个文件", err)
	}
	// 悬浮窗页面可能在应用设置前就来问 OverlayConfig：先给它校正过的样式，开关等 applySettings 再定。
	s.ov.mu.Lock()
	s.ov.cfg = OverlayConfig{IncludeSpeak: st.cur.Overlay.IncludeSpeak, Style: st.cur.Overlay.Style}
	s.ov.mu.Unlock()
	s.setDisplay(st.cur.Overlay)
}

// settings 返回当前设置的副本。
func (s *VoxService) settings() AppSettings {
	s.set.mu.Lock()
	defer s.set.mu.Unlock()
	return s.set.cur
}

// updateSettings 改设置并写盘。f 在锁内执行，只改传进来的副本。写盘失败时内存里照样生效，返回错误。
func (s *VoxService) updateSettings(f func(*AppSettings)) error {
	st := &s.set
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.cur
	f(&next)
	next.fix()
	st.cur = next
	st.fresh = false // 有了改动就以设置文件为准，不再迁移
	if st.path == "" {
		return nil
	}
	if err := saveSettingsFile(st.path, next); err != nil {
		log.Printf("设置：写入 %s 失败：%v", st.path, err)
		return fmt.Errorf("保存设置失败：%w", err)
	}
	return nil
}

// applySettings 在应用启动后（窗口已能创建时）按设置打开悬浮字幕、重新绑定全局热键、拉起启用了的插件。
// 不依赖主窗口：主窗口没打开过、被关掉（隐藏）都一样。
func (s *VoxService) applySettings() {
	st := s.settings()
	if _, err := s.applyOverlay(st.Overlay); err != nil {
		log.Printf("悬浮字幕：%v", err)
	}
	if st.Hotkeys {
		go s.restoreHotkeys()
	}
	s.startPlugins()
}

// LoadSettings 给主窗口加载时用：返回当前设置。legacy 是主窗口 localStorage 里旧的设置（没有就传空串）：
// 还没有设置文件时（第一次用新版启动）把它迁移进来、写盘并立即应用；已有设置文件时忽略它。
func (s *VoxService) LoadSettings(legacy string) (AppSettings, error) {
	s.set.mu.Lock()
	fresh := s.set.fresh
	s.set.mu.Unlock()
	if !fresh {
		return s.settings(), nil
	}
	var old *AppSettings
	if legacy != "" {
		st, err := migrateLegacy(legacy)
		if err != nil {
			log.Printf("设置：旧的界面设置读不出来，改用默认设置：%v", err)
		} else {
			old = &st
		}
	}
	err := s.updateSettings(func(cur *AppSettings) {
		if old != nil {
			*cur = *old
		}
	})
	if old != nil {
		log.Printf("设置：已把主窗口里旧的界面设置迁移到 %s", s.set.path)
		s.applySettings()
	}
	return s.settings(), err
}

// legacySettings 是旧版主窗口存在 localStorage（vox.settings）里的样子。
type legacySettings struct {
	ListenSrc   string `json:"listenSrc"`
	ListenDst   string `json:"listenDst"`
	SpeakSrc    string `json:"speakSrc"`
	SpeakDst    string `json:"speakDst"`
	Program     string `json:"program"`
	Mic         string `json:"mic"`
	ListenModel string `json:"listenModel"`
	SpeakModel  string `json:"speakModel"`
	Overlay     *struct {
		Enabled      bool                `json:"enabled"`
		IncludeSpeak bool                `json:"includeSpeak"`
		Style        *captionstyle.Style `json:"style"`
	} `json:"overlay"`
	VRChat  *LegacyVRChat `json:"vrchat"`
	Hotkeys bool          `json:"hotkeys"`
	// 字幕 / 声音输出开关只在旧版最后一个版本里有，缺省 = 开。
	ListenCaptions *bool `json:"listenCaptions"`
	ListenAudio    *bool `json:"listenAudio"`
	SpeakCaptions  *bool `json:"speakCaptions"`
	SpeakAudio     *bool `json:"speakAudio"`
}

// migrateLegacy 把旧的 localStorage 设置换成 AppSettings：旧版没存过的项取默认值。
func migrateLegacy(raw string) (AppSettings, error) {
	var l legacySettings
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		return AppSettings{}, err
	}
	st := defaultSettings()
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	on := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	set(&st.Listen.Source, l.ListenSrc)
	set(&st.Listen.Target, l.ListenDst)
	set(&st.Speak.Source, l.SpeakSrc)
	set(&st.Speak.Target, l.SpeakDst)
	st.Listen.Program, st.Speak.Mic = l.Program, l.Mic
	st.Listen.Model, st.Speak.Model = l.ListenModel, l.SpeakModel
	on(&st.Listen.Captions, l.ListenCaptions)
	on(&st.Listen.Audio, l.ListenAudio)
	on(&st.Speak.Captions, l.SpeakCaptions)
	on(&st.Speak.Audio, l.SpeakAudio)
	if o := l.Overlay; o != nil {
		st.Overlay.Enabled, st.Overlay.IncludeSpeak = o.Enabled, o.IncludeSpeak
		if o.Style != nil {
			st.Overlay.Style = *o.Style
		}
	}
	st.VRChat = l.VRChat // fix 里搬进插件设置
	st.Hotkeys = l.Hotkeys
	st.fix()
	return st, nil
}

// SetPipelineSettings 保存一条流水线的设置（按 cfg.Kind 分），下次开始（按钮或热键）时用。
func (s *VoxService) SetPipelineSettings(cfg pipeline.Config) error {
	switch cfg.Kind {
	case pipeline.Listen, pipeline.Speak:
	default:
		return fmt.Errorf("没有流水线 %q", cfg.Kind)
	}
	return s.updateSettings(func(st *AppSettings) {
		if cfg.Kind == pipeline.Listen {
			st.Listen = cfg
		} else {
			st.Speak = cfg
		}
	})
}
