// Package desktop 是各桌面客户端外壳共用的 Go 应用核心：单实例、开机自启、托盘可用性、给界面看的状态。
//
// 外壳只管窗口和托盘，业务都在这里，界面经同一组方法（Call）拿数据：
//   - Wails 外壳在进程内直接用 Core；
//   - Electron 外壳起一个 Go 子进程（app/cmd/voxdesktop），经标准输入输出的 JSON 行调用同一个 Core。
//
// 两套外壳共用一把单实例锁（见 instance_unix.go），所以无论先起哪个，同一用户同一时刻只常驻一个 Vox；
// 后起的那个把已常驻的窗口叫出来后自己退出。开机自启项也只有一个文件（$XDG_CONFIG_HOME/autostart/vox.desktop），
// 哪个外壳打开自启就指向哪个外壳。
//
// 窗口策略（ShowAtStart、QuitOnClose）也在这里定，两套外壳照着做：有托盘时关窗只销毁窗口、进程留在托盘；
// 没有托盘（例如没装扩展的 GNOME）时关窗就退出，以免唯一的界面被藏起来再也找不回。
package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/channel"
)

// Options 配置一个 Core。零值字段用缺省值。
type Options struct {
	Shell string   // 外壳名："wails" 或 "electron"，显示给用户、写进自启项
	Exec  []string // 开机自启时要执行的命令（不含 --background，自启项会自己加上）

	ConfigDir    string // 渠道配置目录，缺省 channel.DefaultDir()
	AutostartDir string // 自启项目录，缺省 $XDG_CONFIG_HOME/autostart
}

// Core 是桌面应用核心。方法可以并发调用。
type Core struct {
	opts      Options
	store     *channel.Store
	autostart Autostart
	started   time.Time
	tray      atomic.Bool
}

// New 建一个 Core。只读不写：普通运行不改用户的任何配置，只有用户切换开机自启时才写自启项。
func New(o Options) (*Core, error) {
	if o.Shell == "" || len(o.Exec) == 0 {
		return nil, errors.New("desktop: 缺少 Shell 或 Exec")
	}
	if o.ConfigDir == "" {
		dir, err := channel.DefaultDir()
		if err != nil {
			return nil, err
		}
		o.ConfigDir = dir
	}
	if o.AutostartDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		o.AutostartDir = dir + "/autostart"
	}
	return &Core{
		opts:      o,
		store:     channel.NewStore(o.ConfigDir),
		autostart: Autostart{Dir: o.AutostartDir, Shell: o.Shell, Exec: o.Exec},
		started:   time.Now(),
	}, nil
}

// WatchTray 盯着会话总线上的托盘服务，托盘可用性变化时更新 Tray() 并调用 changed（可为 nil）。
// 先同步查一次再返回；ctx 结束时停止。没有会话总线时当作没有托盘。
func (c *Core) WatchTray(ctx context.Context, changed func(bool)) {
	watchTray(ctx, func(ok bool) {
		if c.tray.Swap(ok) != ok && changed != nil {
			changed(ok)
		}
	})
}

// Tray 报告现在有没有能显示托盘图标的面板。
func (c *Core) Tray() bool { return c.tray.Load() }

// ShowAtStart：启动时要不要开窗口。开机自启（background）且有托盘时只进托盘，其余情况都开窗口。
func ShowAtStart(background, tray bool) bool { return !background || !tray }

// QuitOnClose：关掉窗口时要不要退出。没有托盘就退出，免得留一个看不见也找不回的进程。
func QuitOnClose(tray bool) bool { return !tray }

// State 是界面显示的真实状态。
type State struct {
	Shell     string         `json:"shell"`
	PID       int            `json:"pid"`
	Started   time.Time      `json:"started"`
	Tray      bool           `json:"tray"`
	Autostart AutostartState `json:"autostart"`
	Channels  ChannelsState  `json:"channels"`
}

// ChannelsState 是渠道配置的概况（不含密钥本身）。
type ChannelsState struct {
	Dir   string        `json:"dir"`
	Fresh bool          `json:"fresh"`           // 还没有配置文件，列出的是内置默认渠道
	Error string        `json:"error,omitempty"` // 配置读不出来
	List  []ChannelInfo `json:"list"`
}

// ChannelInfo 是一个渠道的概况。
type ChannelInfo struct {
	Name     string `json:"name"`
	Driver   string `json:"driver"`
	Endpoint string `json:"endpoint,omitempty"`
	Models   int    `json:"models"`
	Key      bool   `json:"key"` // 有没有填密钥
}

// State 读取当前状态。
func (c *Core) State() State {
	s := State{Shell: c.opts.Shell, PID: os.Getpid(), Started: c.started, Tray: c.Tray()}
	s.Autostart = c.autostart.State()
	s.Channels = c.channels()
	return s
}

func (c *Core) channels() ChannelsState {
	cs := ChannelsState{Dir: c.store.Dir(), List: []ChannelInfo{}}
	chs, fresh, err := c.store.Load()
	if err != nil {
		cs.Error = err.Error()
		return cs
	}
	cs.Fresh = fresh
	keys, kerr := c.store.Keys()
	if kerr != nil {
		cs.Error = kerr.Error()
	}
	for _, ch := range chs {
		cs.List = append(cs.List, ChannelInfo{Name: ch.Name, Driver: ch.Driver, Endpoint: ch.Endpoint, Models: len(ch.Models), Key: keys[ch.ID] != ""})
	}
	return cs
}

// SetAutostart 打开或关掉开机自启，返回新状态。
func (c *Core) SetAutostart(on bool) (State, error) {
	if err := c.autostart.Set(on); err != nil {
		return c.State(), err
	}
	return c.State(), nil
}

// Call 是界面调用核心的唯一入口：方法名 + JSON 参数 → 可编码成 JSON 的结果。
// 两套外壳都把界面的调用原样转到这里，所以界面拿到的东西完全一样。
func (c *Core) Call(method string, params json.RawMessage) (any, error) {
	switch method {
	case "state":
		return c.State(), nil
	case "setAutostart":
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.Unmarshal(params, &p); err != nil || p.Enabled == nil {
			return nil, errors.New("setAutostart 需要参数 {\"enabled\": true|false}")
		}
		return c.SetAutostart(*p.Enabled)
	default:
		return nil, fmt.Errorf("不支持的方法 %q", method)
	}
}
