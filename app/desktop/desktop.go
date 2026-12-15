// Package desktop 是各桌面客户端外壳共用的 Go 应用核心：单实例、开机自启、托盘可用性、渠道和密钥的配置、
// 语音输入（全局热键 → 录音 → 识别 → 粘贴 / 剪贴板 / 历史），以及给界面看的状态。
//
// 外壳只管窗口和托盘，业务都在这里，界面经同一组方法（Call）拿数据：
//   - Wails 外壳在进程内直接用 Core；
//   - Electron 外壳起一个 Go 子进程（app/cmd/voxdesktop），经标准输入输出的 JSON 行调用同一个 Core。
//
// 两套外壳共用一把单实例锁（见 instance_unix.go），所以无论先起哪个，同一用户同一时刻只常驻一个 Vox；
// 后起的那个把已常驻的窗口叫出来后自己退出。开机自启项也只有一个文件（$XDG_CONFIG_HOME/autostart/vox.desktop），
// 哪个外壳打开自启就指向哪个外壳。
//
// 核心有变化时经 OnEvent 推给外壳（外壳转给界面、更新托盘图标），界面不用轮询。
//
// 窗口策略（ShowAtStart、QuitOnClose）也在这里定，两套外壳照着做：有托盘时关窗只销毁窗口、进程留在托盘；
// 没有托盘（例如没装扩展的 GNOME）时关窗就退出，以免唯一的界面被藏起来再也找不回。
package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/engine"
)

// Options 配置一个 Core。零值字段用缺省值。
type Options struct {
	Shell string   // 外壳名："wails" 或 "electron"，显示给用户、写进自启项
	Exec  []string // 开机自启时要执行的命令（不含 --background，自启项会自己加上）

	ConfigDir    string // 渠道和语音输入设置的目录，缺省 channel.DefaultDir()
	AutostartDir string // 自启项目录，缺省 $XDG_CONFIG_HOME/autostart
	HistoryPath  string // 语音输入历史，缺省 DefaultHistoryPath()
	KeptAudioDir string // 保留录音的私有目录，缺省和历史同目录下的 kept-audio

	// 下面这些换成假的就能在测试里不碰真实的麦克风、剪贴板、按键和通知。
	Recorder Recorder                   // 缺省录系统默认输入设备
	Output   *Output                    // 缺省 SystemOutput()
	Notify   func(summary, body string) // 缺省发桌面通知
}

// Core 是桌面应用核心。方法可以并发调用。
type Core struct {
	opts      Options
	store     *channel.Store
	settings  *settingsStore
	history   *History
	kept      *keptAudio
	autostart Autostart
	started   time.Time
	tray      atomic.Bool

	recorder Recorder
	output   Output
	notify   func(summary, body string)
	notifier notifier

	eng    *engine.Engine
	tenant *engine.Tenant
	chMu   sync.Mutex // 串行化渠道的读-改-写和重建
	built  atomic.Pointer[built]

	mic        collaborationMic
	listen     listener
	plugins    *pluginHost
	dict       dictation
	hk         hotkeys
	windowOpen atomic.Bool
	closing    atomic.Bool
	testing    atomic.Bool // 识别通路测试进行中
	ctx        context.Context
	cancel     context.CancelFunc
	workerDone chan struct{}
	started2   atomic.Bool

	evMu    sync.Mutex
	onEvent func(name string, data any)
}

// New 建一个 Core。只读不写：普通运行不改用户的任何配置；用户在界面里改设置、切换自启时才写。
// 建好后调用 Start 开始语音输入和全局热键，退出前调用 Close。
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
	if o.HistoryPath == "" {
		p, err := DefaultHistoryPath()
		if err != nil {
			return nil, err
		}
		o.HistoryPath = p
	}
	if o.KeptAudioDir == "" {
		o.KeptAudioDir = filepath.Join(filepath.Dir(o.HistoryPath), "kept-audio")
	}
	eng, ten, err := newTenant()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Core{
		opts:       o,
		store:      channel.NewStore(o.ConfigDir),
		settings:   newSettingsStore(o.ConfigDir),
		history:    NewHistory(o.HistoryPath),
		kept:       &keptAudio{dir: o.KeptAudioDir},
		autostart:  Autostart{Dir: o.AutostartDir, Shell: o.Shell, Exec: o.Exec},
		started:    time.Now(),
		recorder:   o.Recorder,
		notify:     o.Notify,
		eng:        eng,
		tenant:     ten,
		ctx:        ctx,
		cancel:     cancel,
		workerDone: make(chan struct{}),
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
	c.dict.jobs = make(chan *job, maxQueued)
	c.chMu.Lock()
	c.rebuild(false)
	c.chMu.Unlock()
	return c, nil
}

// OnEvent 设置推送给外壳的事件（在核心的协程里调用，要立即返回）：
//
//	"dictation"  DictationStatus  语音输入状态变了（录音电平约每 100 ms 一次）
//	"changed"    nil              配置、热键等变了，界面重新取 state
//	"history"    nil              历史多了一条，界面重新取历史
func (c *Core) OnEvent(fn func(name string, data any)) {
	c.evMu.Lock()
	c.onEvent = fn
	c.evMu.Unlock()
}

func (c *Core) emit(name string, data any) {
	c.evMu.Lock()
	fn := c.onEvent
	c.evMu.Unlock()
	if fn != nil {
		fn(name, data)
	}
}

// Start 开始语音输入（后台识别协程）和全局热键（在后台探测 portal，上次启用过就重新绑定）。只能调一次。
func (c *Core) Start() {
	if c.started2.Swap(true) {
		return
	}
	go c.worker()
	c.plugins.start()
	c.startHotkeys()
}

// Close 停止录音、取消识别、放开全局热键和音频连接。退出前调用。
func (c *Core) Close() {
	if c.closing.Swap(true) {
		return
	}
	c.CancelDictation()
	c.setCollaborationMic(false)
	c.stopListening()
	c.plugins.close()
	c.cancel()
	if c.started2.Load() {
		c.dict.mu.Lock()
		close(c.dict.jobs)
		c.dict.mu.Unlock()
		select {
		case <-c.workerDone:
		case <-time.After(3 * time.Second):
		}
		c.closeHotkeys()
	}
	c.recorder.Close()
	c.notifier.close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.eng.Shutdown(ctx)
}

// SetWindowOpen 由外壳在开窗、关窗时调用：窗口关着时语音输入失败会发桌面通知。
func (c *Core) SetWindowOpen(open bool) { c.windowOpen.Store(open) }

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

// State 是界面显示的真实状态。不含任何密钥。
type State struct {
	Shell         string             `json:"shell"`
	PID           int                `json:"pid"`
	Started       time.Time          `json:"started"`
	Tray          bool               `json:"tray"`
	Autostart     AutostartState     `json:"autostart"`
	Channels      ChannelsState      `json:"channels"`
	Protocols     []channel.Protocol `json:"protocols"`
	Models        []TranscribeModel  `json:"models"` // 能做语音输入的模型
	Settings      Settings           `json:"settings"`
	SettingsError string             `json:"settingsError,omitempty"`
	Hotkey        HotkeyState        `json:"hotkey"`
	Output        OutputTools        `json:"output"`
	Dictation     DictationStatus    `json:"dictation"`
	HistoryPath   string             `json:"historyPath"`
	KeptAudio     *KeptAudio         `json:"keptAudio,omitempty"` // 保留着的录音；nil = 没有
	KeptAudioDir  string             `json:"keptAudioDir"`
}

// State 读取当前状态。
func (c *Core) State() State {
	b := c.current()
	s := State{Shell: c.opts.Shell, PID: os.Getpid(), Started: c.started, Tray: c.Tray(),
		Autostart: c.autostart.State(), Channels: b.state, Protocols: channel.Protocols(), Models: b.models,
		Hotkey: c.Hotkey(), Output: c.output.Tools(), Dictation: c.dictationStatus(), HistoryPath: c.history.path,
		KeptAudio: c.kept.info(), KeptAudioDir: c.kept.dir}
	st, err := c.settings.get()
	if err != nil {
		s.SettingsError = err.Error()
	}
	s.Settings = st
	return s
}

// SetAutostart 打开或关掉开机自启，返回新状态。
func (c *Core) SetAutostart(on bool) (State, error) {
	if err := c.autostart.Set(on); err != nil {
		return c.State(), err
	}
	return c.State(), nil
}

// UpdateSettings 改语音输入的设置（只改给了的字段），立即生效。调小历史上限时马上删掉多出来的旧记录；
// 关掉「保留录音」时马上删掉保留的录音（在设置写进去之后删，见 keep.go 的竞争说明）。
func (c *Core) UpdateSettings(p SettingsPatch) (Settings, error) {
	st, err := c.settings.update(func(s *Settings) error {
		if p.Model != nil {
			s.Model = *p.Model
		}
		if p.Language != nil {
			s.Language = *p.Language
		}
		if p.Output != nil {
			s.Output = *p.Output
		}
		if p.StripPunctuation != nil {
			s.StripPunctuation = *p.StripPunctuation
			if !s.StripPunctuation {
				s.SentenceBreak = false
			}
		}
		if p.SentenceBreak != nil {
			s.SentenceBreak = *p.SentenceBreak
		}
		if p.HotkeyMode != nil {
			s.HotkeyMode = *p.HotkeyMode
		}
		if p.Microphone != nil {
			s.Microphone = *p.Microphone
		}
		if p.HistoryLimit != nil {
			s.HistoryLimit = *p.HistoryLimit
		}
		if p.KeepAudio != nil {
			s.KeepAudio = *p.KeepAudio
		}
		if p.Streaming != nil {
			s.Streaming = *p.Streaming
		}
		if p.CleanAudio != nil {
			s.CleanAudio = *p.CleanAudio
		}
		if p.MaxSeconds != nil {
			s.MaxSeconds = *p.MaxSeconds
		}
		if p.SilenceStopMs != nil {
			s.SilenceStopMs = *p.SilenceStopMs
		}
		return nil
	})
	if err != nil {
		return st, err
	}
	if !st.KeepAudio {
		if cerr := c.kept.clear(); cerr != nil {
			err = fmt.Errorf("设置已保存，但没能删掉保留的录音 %s：%w", c.kept.path(), cerr)
		}
	}
	if p.HistoryLimit != nil {
		if n, terr := c.history.Trim(st.HistoryLimit); terr != nil {
			err = errors.Join(err, fmt.Errorf("设置已保存，但没能按上限删掉旧历史：%w", terr))
		} else if n > 0 {
			c.emit("history", nil)
		}
	}
	c.emit("changed", nil)
	c.dictationChanged() // 托盘的「重新识别上一段」跟着保留录音的开关变
	return st, err
}

// SettingsPatch 是 UpdateSettings 的参数：nil 字段不改。热键开关走 EnableHotkey。
type SettingsPatch struct {
	Model            *string `json:"model"`
	Language         *string `json:"language"`
	Output           *string `json:"output"`
	StripPunctuation *bool   `json:"stripPunctuation"`
	SentenceBreak    *bool   `json:"sentenceBreak"`
	HotkeyMode       *string `json:"hotkeyMode"`
	Microphone       *string `json:"microphone"` // "" = 系统默认
	HistoryLimit     *int    `json:"historyLimit"`
	KeepAudio        *bool   `json:"keepAudio"`
	Streaming        *bool   `json:"streaming"`
	CleanAudio       *bool   `json:"cleanAudio"`
	MaxSeconds       *int    `json:"maxSeconds"`
	SilenceStopMs    *int    `json:"silenceStopMs"`
}

// CopyHistory 把一条历史复制到剪贴板。
func (c *Core) CopyHistory(id string) error {
	e, ok := c.history.Get(id)
	if !ok {
		return errors.New("这条历史已经不在了")
	}
	if e.Text == "" {
		return errors.New("这条没有识别出文字，没什么可复制的")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	_, err := c.output.Copy(ctx, e.Text)
	return err
}

// Call 是界面调用核心的唯一入口：方法名 + JSON 参数 → 可编码成 JSON 的结果。
// 两套外壳都把界面的调用原样转到这里，所以界面拿到的东西完全一样。参数里多出来的字段报错，不悄悄忽略。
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
	case "pluginPackages":
		return localPackages(), nil
	case "viewBundle", "viewData", "viewEvent", "viewSource", "viewWindow", "viewLayer", "hideLayers":
		return c.plugins.viewCall(method, params)
	case "workspace", "installPlugin", "enablePlugin", "configurePlugin", "removePlugin", "bindOutput", "pauseSending", "collaborationMic":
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
			return nil, errors.New("密钥是空的；要清除请用「清除密钥」")
		}
		return ok(c.SetKey(p.ID, p.Key))
	case "updateSettings":
		var p SettingsPatch
		if err := decode(params, &p); err != nil {
			return nil, fmt.Errorf("updateSettings 参数不对：%v", err)
		}
		_, err := c.UpdateSettings(p)
		return ok(err)
	case "setHotkey":
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decode(params, &p); err != nil || p.Enabled == nil {
			return nil, errors.New("setHotkey 需要参数 {\"enabled\": true|false}")
		}
		_, err := c.EnableHotkey(*p.Enabled)
		return ok(err)
	case "configureHotkey":
		return ok(c.ConfigureHotkey())
	case "record":
		var p struct {
			Action string `json:"action"`
			Source string `json:"source"` // window（缺省，界面按钮）或 tray（托盘菜单）
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		switch p.Source {
		case "":
			p.Source = SourceWindow
		case SourceWindow, SourceTray:
		default:
			return nil, fmt.Errorf("record 的 source 只能是 window / tray，收到 %q", p.Source)
		}
		switch p.Action {
		case "start":
			// 失败原因已经记在语音输入状态里，界面按状态显示
			_ = c.StartRecording(p.Source)
		case "stop":
			c.StopRecording()
		case "cancel":
			c.CancelDictation()
		default:
			return nil, fmt.Errorf("record 的 action 只能是 start / stop / cancel，收到 %q", p.Action)
		}
		return c.dictationStatus(), nil
	case "retry":
		var p struct {
			Source string `json:"source"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		switch p.Source {
		case "":
			p.Source = SourceWindow
		case SourceWindow, SourceTray:
		default:
			return nil, fmt.Errorf("retry 的 source 只能是 window / tray，收到 %q", p.Source)
		}
		if err := c.Retry(p.Source); err != nil {
			if p.Source == SourceTray {
				c.fail(err) // 托盘没有地方显示返回的错误：记进状态，窗口关着时发通知
			}
			return nil, err
		}
		return c.dictationStatus(), nil
	case "clearKeptAudio":
		if err := decode(params, &struct{}{}); err != nil {
			return nil, err
		}
		err := c.kept.clear()
		c.emit("changed", nil)
		c.dictationChanged()
		return ok(err)
	case "diagnose":
		if err := decode(params, &struct{}{}); err != nil {
			return nil, err
		}
		return c.Diagnose(), nil
	case "testModel":
		// 会调用服务商、可能计费：只由界面上用户点的按钮发起。
		var p struct {
			Target string `json:"target"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return c.TestModel(p.Target)
	case "microphones":
		if err := decode(params, &struct{}{}); err != nil {
			return nil, err
		}
		return c.Microphones(), nil
	case "history":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decode(params, &p); err != nil {
			return nil, err
		}
		return c.history.List(p.Query, p.Limit), nil
	case "copyHistory", "deleteHistory":
		var p struct {
			ID string `json:"id"`
		}
		if err := decode(params, &p); err != nil || p.ID == "" {
			return nil, fmt.Errorf("%s 需要参数 {\"id\": \"…\"}", method)
		}
		if method == "copyHistory" {
			return nil, c.CopyHistory(p.ID)
		}
		err := c.history.Delete(p.ID)
		return nil, err
	case "clearHistory":
		return nil, c.history.Clear()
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
