// Package desktop 提供可嵌入的桌面服务：宿主能力（渠道配置、模型调用、麦克风、文字输出、
// 全局热键、通知）、插件进程和收发，以及实时翻译、单实例和自启。
// 语音输入等具体应用由插件提供，核心不认识具体插件。宿主可直接调用 Go 方法或使用 Core.Call，
// 通过 Core.OnEvent 接收状态变化。
package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/engine"
)

// Options 配置一个 Core。零值字段用缺省值。
type Options struct {
	Shell string   // 可选的宿主标识，记录到自启项
	Exec  []string // 仅写入自启项或热键注册文件时需要。自启时自动追加 --background。

	ConfigDir    string // 渠道和插件数据目录，缺省 channel.DefaultDir()
	AutostartDir string // 自启项目录，缺省 $XDG_CONFIG_HOME/autostart

	// GitHubAPI 是查插件发布和下载的 GitHub API 地址，缺省 https://api.github.com；测试或镜像可覆盖。
	GitHubAPI string
	// HTTPClient 用于下载插件发布包；nil 用默认客户端（两分钟超时）。
	HTTPClient *http.Client

	// Processors 按宿主指定的本地标识注册，只有 bindOutput 明确列出才能参与选路。
	Processors map[string]Processor

	// 下面这些换成假的就能在测试里不碰真实的麦克风、剪贴板、按键和通知。
	Recorder Recorder                   // 缺省录系统默认输入设备
	Output   *Output                    // 缺省 SystemOutput()
	Notify   func(summary, body string) // 缺省发桌面通知
}

// Core 是桌面应用核心。方法可以并发调用。
type Core struct {
	opts      Options
	store     *channel.Store
	autostart Autostart
	started   time.Time

	recorder Recorder
	output   Output
	notify   func(summary, body string)
	notifier notifier

	eng    *engine.Engine
	tenant *engine.Tenant
	chMu   sync.Mutex // 串行化渠道的读-改-写和重建
	built  atomic.Pointer[built]

	sources    audioSources
	listen     listener
	plugins    *pluginHost
	routes     routes
	hk         hotkeys
	windowOpen atomic.Bool
	closing    atomic.Bool
	ctx        context.Context
	cancel     context.CancelFunc
	started2   atomic.Bool

	evMu    sync.Mutex
	onEvent func(name string, data any)
}

// New 建一个 Core。只读不写：普通运行不改用户的任何配置；显式修改设置或切换自启时才写。
// 建好后调用 Start 开始语音输入和全局热键，退出前调用 Close。
func New(o Options) (*Core, error) {
	o.Processors = maps.Clone(o.Processors)
	for id, p := range o.Processors {
		if !plugin.ID(id) || !p.valid() {
			return nil, errors.New("本机处理器的标识或能力声明无效")
		}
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
	eng, ten, err := newTenant()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Core{
		opts:      o,
		store:     channel.NewStore(o.ConfigDir),
		autostart: Autostart{Dir: o.AutostartDir, Shell: o.Shell, Exec: o.Exec},
		started:   time.Now(),
		recorder:  o.Recorder,
		notify:    o.Notify,
		eng:       eng,
		tenant:    ten,
		ctx:       ctx,
		cancel:    cancel,
	}
	if c.recorder == nil {
		c.recorder = newRecorder()
	}
	if o.Output != nil {
		c.output = *o.Output
	} else {
		c.output = SystemOutput()
	}
	if c.notify == nil {
		c.notify = c.notifier.send
	}
	c.plugins = newPluginHost(ctx, o.ConfigDir, c.emit)
	c.plugins.core = c
	c.plugins.githubAPI = o.GitHubAPI
	c.plugins.httpClient = o.HTTPClient
	for _, id := range sortedKeys(o.Processors) {
		p := o.Processors[id]
		c.plugins.processors = append(c.plugins.processors, ProcessorInfo{
			ID: id, Input: formatInfo(p.Input, p.InputRate), Output: formatInfo(p.Output, p.OutputRate),
		})
	}
	c.hk.core = c
	c.routes.wake = make(chan struct{}, 1)
	c.chMu.Lock()
	c.rebuild(false)
	c.chMu.Unlock()
	return c, nil
}

// OnEvent 设置推送给宿主的事件（在核心的协程里调用，要立即返回）：
//
//	"dictation"  DictationStatus  语音输入状态变了（录音电平约每 100 ms 一次）
//	"changed"    nil              配置、热键等变了，宿主重新取 state
//	"history"    nil              历史多了一条，宿主重新取历史
//	"workspace"  Workspace        插件状态、来源或授权发生变化
//	"listening"  Listening        本机实时翻译开始或停止
func (c *Core) OnEvent(fn func(name string, data any)) {
	c.evMu.Lock()
	c.onEvent = fn
	c.evMu.Unlock()
}

func (c *Core) emit(name string, data any) {
	c.evMu.Lock()
	fn := c.onEvent
	c.evMu.Unlock()
	c.routes.changed(name)
	if fn != nil {
		fn(name, data)
	}
}

// Start 开始后台服务：探测全局热键、启动已启用的插件和本机收发。只能调一次。
func (c *Core) Start() {
	if c.started2.Swap(true) {
		return
	}
	c.startHotkeys()
	c.plugins.start()
	go c.runRoutes()
}

// Close 停止插件、放开全局热键和音频连接。退出前调用。
func (c *Core) Close() {
	if c.closing.Swap(true) {
		return
	}
	c.setCollaborationMic(false)
	c.stopListening()
	c.plugins.close()
	c.cancel()
	if c.started2.Load() {
		c.closeHotkeys()
	}
	c.recorder.Close()
	c.notifier.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.eng.Shutdown(ctx)
}

// SetWindowOpen 由外壳在开窗、关窗时调用：窗口关着时插件能力失败才发桌面通知。
func (c *Core) SetWindowOpen(open bool) { c.windowOpen.Store(open) }

// State 是桌面服务的状态，不含密钥。
type State struct {
	Shell        string             `json:"shell"`
	PID          int                `json:"pid"`
	Started      time.Time          `json:"started"`
	Autostart    AutostartState     `json:"autostart"`
	Channels     ChannelsState      `json:"channels"`
	Protocols    []channel.Protocol `json:"protocols"`
	Models       []TranscribeModel  `json:"models"`       // 能做语音输入的模型
	Translations []TranslationModel `json:"translations"` // 能做实时翻译的模型
	Output       OutputTools        `json:"output"`
}

// State 读取当前状态。
func (c *Core) State() State {
	b := c.current()
	return State{Shell: c.opts.Shell, PID: os.Getpid(), Started: c.started,
		Autostart: c.autostart.State(), Channels: b.state, Protocols: channel.Protocols(), Models: b.models, Translations: append([]TranslationModel{}, b.translations...),
		Output: c.output.Tools()}
}

// SetAutostart 打开或关掉开机自启，返回新状态。
func (c *Core) SetAutostart(on bool) (State, error) {
	if err := c.autostart.Set(on); err != nil {
		return c.State(), err
	}
	return c.State(), nil
}

// Call 按方法名和 JSON 参数调用核心，返回可编码为 JSON 的结果。
func (c *Core) Call(method string, params json.RawMessage) (any, error) {
	ok := func(err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return c.State(), nil
	}
	switch method {
	case "listening", "programs", "listen", "stopListening":
		return c.listeningCall(method, params)
	case "viewBundle", "viewData", "viewEvent", "viewSource":
		return c.plugins.viewCall(method, params)
	case "setRoute":
		return c.routeCall(params)
	case "workspace", "installPlugin", "enablePlugin", "configurePlugin", "setPluginCapabilities", "removePlugin", "pluginReleases", "installPluginRelease", "planOutput", "bindOutput", "pauseSending", "collaborationMic", "setPersonalLanguage":
		return c.workspaceCall(method, params)
	case "state":
		return c.State(), nil
	case "setAutostart":
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decode(params, &p); err != nil || p.Enabled == nil {
			return nil, errors.New("setAutostart 需要参数 {\"enabled\": true|false}")
		}
		return c.SetAutostart(*p.Enabled)
	case "saveChannel":
		var p struct {
			Channel *channel.Channel `json:"channel"`
		}
		if err := decode(params, &p); err != nil || p.Channel == nil {
			return nil, fmt.Errorf("saveChannel 需要参数 {\"channel\": {...}}：%v", err)
		}
		id, err := c.SaveChannel(*p.Channel)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": id, "state": c.State()}, nil
	case "deleteChannel", "clearKey":
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(params, &p); err != nil || p.ID == "" {
			return nil, fmt.Errorf("%s 需要参数 {\"id\": \"渠道 ID\"}", method)
		}
		if method == "clearKey" {
			return ok(c.SetKey(p.ID, ""))
		}
		return ok(c.DeleteChannel(p.ID))
	case "setKey":
		var p struct {
			ID  string `json:"id"`
			Key string `json:"key"`
		}
		if err := decode(params, &p); err != nil || p.ID == "" {
			return nil, errors.New("setKey 需要参数 {\"id\": \"渠道 ID\", \"key\": \"密钥\"}") // 不带解析错误：里面可能有密钥片段
		}
		if p.Key == "" {
			return nil, errors.New("密钥是空的，清除密钥请用 clearKey")
		}
		return ok(c.SetKey(p.ID, p.Key))
	case "microphones":
		if err := decode(params, &struct{}{}); err != nil {
			return nil, err
		}
		return c.Microphones(), nil
	case "windowOpen":
		var p struct {
			Open bool `json:"open"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		c.SetWindowOpen(p.Open)
		return nil, nil
	default:
		return nil, fmt.Errorf("不支持的方法 %q", method)
	}
}

// decode 严格解析参数：多出来的字段报错。空参数当 {}。
func decode(params json.RawMessage, v any) error {
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage("{}")
	}
	d := json.NewDecoder(bytesReader(params))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
