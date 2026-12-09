package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/pluginhost"
	"github.com/w23x0/Vox/gateway"
)

// 独立运行的插件（VRChat 聊天框这类）：外壳负责安装、启停、设置和崩溃后的状态显示（app/pluginhost），
// 插件自己连本机插件接口（app/pluginapi）。启用与否和设置值跟其他设置一起存在 app-settings.json 的 plugins 里。
//
// 插件目录两处：App 可执行文件旁边的 plugins/（随 App 附带，只读，不能卸载），
// 和 $XDG_DATA_HOME/vox/plugins/（用户装的；同 id 的盖过附带的，用来升级）。

const eventPlugins = "plugins"

func init() {
	application.RegisterEvent[PluginsView](eventPlugins)
}

// PluginSettings 是存下来的一个插件的设置。
type PluginSettings struct {
	Enabled bool           `json:"enabled"`
	Values  map[string]any `json:"values,omitempty"`
}

// PluginView 是「插件」设置页上的一个插件。
type PluginView struct {
	pluginhost.Plugin
	Enabled bool             `json:"enabled"`
	Values  map[string]any   `json:"values"` // 合好默认值的设置
	State   pluginhost.State `json:"state"`
}

// PluginsView 是「插件」设置页的全部内容。
type PluginsView struct {
	Plugins  []PluginView         `json:"plugins"`
	Problems []pluginhost.Problem `json:"problems"` // 读不出来的插件
	UserDir  string               `json:"userDir"`  // 用户插件目录
	// APIError 非空时本机接口没开（插件连不上），是给用户看的原因。
	APIError string `json:"apiError,omitempty"`
}

type pluginState struct {
	once sync.Once
	host *pluginhost.Host
	mu   sync.Mutex // 串行化启停 / 安装，免得同一个插件被两个操作同时拉起
}

func (s *VoxService) plugins() *pluginhost.Host {
	ps := &s.plug
	ps.once.Do(func() {
		var bundled, user string
		if exe, err := os.Executable(); err == nil {
			if exe, err = filepath.EvalSymlinks(exe); err == nil {
				bundled = filepath.Join(filepath.Dir(exe), "plugins")
			}
		}
		if dir, err := dataDir(); err == nil {
			user = filepath.Join(dir, "vox", "plugins")
		} else {
			log.Printf("插件：找不到用户数据目录，不能安装插件：%v", err)
		}
		ps.host = pluginhost.New(pluginhost.Options{Bundled: bundled, User: user, Env: s.pluginEnv, OnChange: s.emitPlugins})
	})
	return ps.host
}

// dataDir 是 $XDG_DATA_HOME，缺省 ~/.local/share。
func dataDir() (string, error) {
	if d := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(d) {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share"), nil
}

// pluginEnv 是启动插件时给的环境变量：本机接口地址和令牌。
func (s *VoxService) pluginEnv() []string {
	s.api.mu.Lock()
	tok := s.api.token
	s.api.mu.Unlock()
	if tok == "" {
		if p, err := gateway.DefaultTokenPath(); err == nil {
			tok, _ = gateway.LoadOrCreateToken(p)
		}
	}
	return []string{"VOX_URL=http://" + apiAddr, "VOX_TOKEN=" + tok}
}

// Plugins 返回「插件」设置页的内容。
func (s *VoxService) Plugins() PluginsView {
	h := s.plugins()
	list, probs := h.Scan()
	saved := s.settings().Plugins
	v := PluginsView{Plugins: []PluginView{}, Problems: nonNil(probs)}
	for _, p := range list {
		st := saved[p.ID]
		v.Plugins = append(v.Plugins, PluginView{Plugin: p, Enabled: st.Enabled, Values: p.Values(st.Values), State: h.State(p.ID)})
	}
	if dir, err := dataDir(); err == nil {
		v.UserDir = filepath.Join(dir, "vox", "plugins")
	}
	if api := s.APIStatus(); !api.Listening {
		v.APIError = "本机接口没有打开，插件连不上外壳"
		if api.Error != "" {
			v.APIError += "：" + api.Error
		}
	}
	return v
}

func (s *VoxService) emitPlugins() {
	if s.app != nil {
		s.app.Event.Emit(eventPlugins, s.Plugins())
	}
}

// startPlugins 在应用启动后按设置拉起启用了的插件。
func (s *VoxService) startPlugins() {
	s.plug.mu.Lock()
	defer s.plug.mu.Unlock()
	h := s.plugins()
	list, probs := h.Scan()
	for _, p := range probs {
		log.Printf("插件：%s：%s", p.Dir, p.Error)
	}
	saved := s.settings().Plugins
	for _, p := range list {
		if st := saved[p.ID]; st.Enabled {
			if err := h.Start(p, p.Values(st.Values)); err != nil {
				log.Printf("插件：%v", err)
			}
		}
	}
}

// SetPluginEnabled 启用（并启动）或停用（并停止）一个插件，记住选择。
func (s *VoxService) SetPluginEnabled(id string, on bool) (PluginsView, error) {
	s.plug.mu.Lock()
	defer s.plug.mu.Unlock()
	h := s.plugins()
	p, err := h.Find(id)
	if err != nil {
		return s.Plugins(), err
	}
	var st PluginSettings
	err = s.updateSettings(func(cur *AppSettings) {
		st = cur.Plugins[id]
		st.Enabled = on
		cur.Plugins = withPlugin(cur.Plugins, id, st)
	})
	if on {
		if serr := h.Start(p, p.Values(st.Values)); serr != nil {
			err = serr
		}
	} else {
		h.Stop(id)
	}
	return s.Plugins(), err
}

// SetPluginSettings 保存一个插件的设置；插件在跑就重启它，让新设置生效。
func (s *VoxService) SetPluginSettings(id string, values map[string]any) (PluginsView, error) {
	s.plug.mu.Lock()
	defer s.plug.mu.Unlock()
	h := s.plugins()
	p, err := h.Find(id)
	if err != nil {
		return s.Plugins(), err
	}
	if err := p.CheckValues(values); err != nil {
		return s.Plugins(), err
	}
	var st PluginSettings
	err = s.updateSettings(func(cur *AppSettings) {
		st = cur.Plugins[id]
		st.Values = values
		cur.Plugins = withPlugin(cur.Plugins, id, st)
	})
	if st.Enabled {
		if serr := h.Start(p, p.Values(values)); serr != nil {
			err = serr
		}
	}
	return s.Plugins(), err
}

// RestartPlugin 重新启动一个启用了的插件（崩溃后用户点「重新启动」）。
func (s *VoxService) RestartPlugin(id string) (PluginsView, error) {
	return s.SetPluginEnabled(id, true)
}

// InstallPlugin 从本地文件夹或一个地址（http(s)://…，.zip / .tar.gz）安装插件；同 id 的已装插件被替换。
// 装的插件之前启用着就用新版本重启。新装的插件默认不启用。
func (s *VoxService) InstallPlugin(source string) (PluginsView, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return s.Plugins(), errors.New("填一个文件夹路径或地址")
	}
	s.plug.mu.Lock()
	defer s.plug.mu.Unlock()
	h := s.plugins()
	var p pluginhost.Plugin
	var err error
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		p, err = h.InstallURL(context.Background(), source)
	} else {
		if strings.HasPrefix(source, "~/") {
			if home, herr := os.UserHomeDir(); herr == nil {
				source = filepath.Join(home, source[2:])
			}
		}
		if !filepath.IsAbs(source) {
			return s.Plugins(), errors.New("文件夹要写完整路径（以 / 或 ~/ 开头）")
		}
		p, err = h.InstallDir(source)
	}
	if err != nil {
		return s.Plugins(), fmt.Errorf("安装失败：%w", err)
	}
	log.Printf("插件：已安装 %s %s 到 %s", p.ID, p.Version, p.Dir)
	if st := s.settings().Plugins[p.ID]; st.Enabled {
		if serr := h.Start(p, p.Values(st.Values)); serr != nil {
			err = serr
		}
	}
	s.emitPlugins()
	return s.Plugins(), err
}

// RemovePlugin 卸载用户装的插件，连同它的设置。
func (s *VoxService) RemovePlugin(id string) (PluginsView, error) {
	s.plug.mu.Lock()
	defer s.plug.mu.Unlock()
	if err := s.plugins().Remove(id); err != nil {
		return s.Plugins(), err
	}
	err := s.updateSettings(func(cur *AppSettings) {
		next := map[string]PluginSettings{}
		for k, v := range cur.Plugins {
			if k != id {
				next[k] = v
			}
		}
		cur.Plugins = next
	})
	return s.Plugins(), err
}

// withPlugin 返回改了一个插件之后的新表（不改原表：updateSettings 拿到的是浅拷贝）。
func withPlugin(m map[string]PluginSettings, id string, st PluginSettings) map[string]PluginSettings {
	next := make(map[string]PluginSettings, len(m)+1)
	for k, v := range m {
		next[k] = v
	}
	next[id] = st
	return next
}

// closePlugins 在退出时停掉所有插件。
func (s *VoxService) closePlugins() {
	if s.plug.host != nil {
		s.plug.host.StopAll()
	}
}
