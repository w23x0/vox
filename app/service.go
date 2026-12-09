package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/borrow"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/app/pipeline"
	nodedrv "github.com/w23x0/Vox/drivers/node" // 也注册了 node driver：借来的机器靠它当上游
	"github.com/w23x0/Vox/engine"
)

// 推给前端的事件。RegisterEvent 让绑定生成器给前端生成带类型的事件定义。
const (
	eventStatus  = "status"
	eventCaption = "caption"
	eventAudio   = "audio" // 音频服务连上/断开
)

func init() {
	application.RegisterEvent[pipeline.Status](eventStatus)
	application.RegisterEvent[captionfeed.Snapshot](eventCaption) // 字幕总线上的快照（captions.go）
	application.RegisterEvent[AudioStatus](eventAudio)
}

// VoxService 是暴露给前端的全部方法（Wails 把导出方法生成成 TS 函数）。
// 它持有进程内嵌的内核（engine）和音频系统，前端只拿到列表、状态和字幕，碰不到密钥。
type VoxService struct {
	app *application.App

	sys *audio.System
	eng *engine.Engine

	mu       sync.Mutex
	channels []channel.Channel // 模型配置：渠道 → 模型（channels.go）
	chPath   string            // 渠道文件；空 = 读不出来，不写（原因在 chErr）
	chErr    string
	keys     map[string]string // 钥匙串里的密钥，按渠道 ID，只有填了的
	entries  []channel.Entry   // 上次 rebuild 的「渠道 × 模型」，带打不开的原因
	tenant   *engine.Tenant    // 启动后一直在（没有模型时是空的），改设置用 Replace 整体换 profile
	borrow   *borrow.Store     // 借来的机器（borrow.go）；名单文件读不出来时为 nil
	bErr     string            // 名单读不出来的原因
	running  map[pipeline.Kind]*pipeline.Pipeline

	api apiState      // App 开的内核接口（api.go）
	set settingsState // 界面和功能设置（settings.go）

	ov   overlayState // 悬浮字幕窗（overlay.go）
	hk   hotkeyState  // 全局热键（hotkeys.go）
	vrc  vrchatState  // VRChat 聊天框输出（vrchat.go）
	cap  captionState // 字幕总线和插件输入（captions.go）
	plug pluginState  // 独立运行的插件（plugins.go）

	rec     *captionfeed.Recorder // 命令行 -record：录字幕快照（开发用），nil = 不录
	ovStats bool                  // 命令行 -overlay-stats：悬浮窗页面统计帧率并写日志（开发用）
}

// ServiceStartup 在窗口出现前由 Wails 调用。
//
// 音频服务（PipeWire / PulseAudio）连不上不算启动失败：窗口照常出来，界面提示「音频服务不可用」，
// audio 层在后台一直重连，连上后通过 audio 事件告诉界面。
func (s *VoxService) ServiceStartup(ctx context.Context, _ application.ServiceOptions) error {
	s.loadSettings() // 只读文件；按设置打开悬浮窗等要等应用启动后（applySettings）
	s.startCaptionBridge()
	s.startHotkeys() // 后台探测 portal，不支持也不影响启动
	s.sys = audio.OpenBackground()
	if err := s.sys.Status(); err != nil {
		log.Printf("音频服务暂不可用，后台继续重连：%v", err)
	}
	s.sys.OnStatus(func() {
		st := s.AudioStatus()
		if st.OK {
			log.Printf("音频服务已连上")
		} else {
			log.Printf("音频服务断开：%s", st.Detail)
		}
		s.app.Event.Emit(eventAudio, st)
	})
	s.eng = engine.New(nil)
	s.running = map[pipeline.Kind]*pipeline.Pipeline{}
	s.loadChannels()
	s.loadBorrow()
	if err := s.rebuild(); err != nil {
		return err
	}
	s.startAPI() // 开不起来只在「接口」页提示，不影响翻译
	return nil
}

// ServiceShutdown 在退出时调用（托盘菜单「退出」、Ctrl+C、SIGTERM 都会走到；关主窗口只是隐藏，不退出）：
// 停流水线、关内核、卸载虚拟麦克风。
func (s *VoxService) ServiceShutdown() error {
	defer s.closePlugins()
	defer s.closeVRChat() // 关掉亮着的 typing 指示
	defer s.closeHotkeys()
	defer s.closeAPI()
	if s.rec != nil {
		defer func() {
			if err := s.rec.Close(); err != nil {
				log.Printf("-record: %v", err)
			}
		}()
	}
	if s.sys == nil { // ServiceStartup 没走到（启动早期就退出了），没有要收拾的
		return nil
	}
	s.mu.Lock()
	ps := make([]*pipeline.Pipeline, 0, len(s.running))
	for _, p := range s.running {
		ps = append(ps, p)
	}
	s.mu.Unlock()
	for _, p := range ps {
		p.Stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.eng.Shutdown(ctx)
	s.sys.Close()
	return nil
}

// tenantID 是 App 的内核租户：流水线和接口进来的请求都用它。
const tenantID = "local"

// rebuild 按当前的渠道、密钥和借来的机器换上租户的 profile：每个「渠道 × 模型」变成 profile（打不开的记下原因、
// 不交给租户，见 channel.Build），借来的机器的模型由内核和本机同名的合成路线（drivers/node.Merge）。
// 不关租户：正在进行的会话（流水线、接口进来的）继续用旧模型直到结束，新会话用新配置（engine.Tenant.Replace）。
// 新配置打不开时整体不换，返回错误。第一次调用时创建租户。
func (s *VoxService) rebuild() error {
	profiles, entries := channel.Build(s.channels, s.keys)
	var mine []string
	if s.borrow != nil {
		merged, m, err := nodedrv.Merge(profiles, s.borrow.Machines())
		if err != nil {
			// 名单被手改坏了之类：借来的机器先不用，本机的模型照常。
			log.Printf("借来的机器：%v", err)
		} else {
			profiles, mine = merged, m
		}
	}
	if s.tenant != nil {
		if err := s.tenant.Replace(profiles, mine); err != nil {
			return err
		}
	} else {
		t, err := s.eng.AddTenant(engine.TenantConfig{ID: tenantID, Profiles: profiles, MyMachines: mine})
		if err != nil {
			return err
		}
		s.tenant = t
	}
	s.entries = entries
	return nil
}

// Options 是界面下拉框用的语种显示名（和厂商无关，哪个模型支持哪些语种见 Models）。
type Options struct {
	Languages []pipeline.Language `json:"languages"`
}

func (s *VoxService) Options() Options {
	return Options{Languages: pipeline.Languages}
}

// Models 列出能做实时翻译的模型（流水线的模型下拉框用）：以 driver 打开后声明的能力为准，显示「渠道名 / 模型名」。
func (s *VoxService) Models() []pipeline.Model {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pipeline.Models(s.tenant, s.entries)
}

// AudioStatus 是到音频服务的连接状态。
type AudioStatus struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"` // 不可用时的原因（给排查用的原始错误）
}

// AudioStatus 告诉界面音频服务是否可用。断开期间 audio 层在后台重连，状态变化时推 audio 事件。
func (s *VoxService) AudioStatus() AudioStatus {
	if err := s.sys.Status(); err != nil {
		return AudioStatus{Detail: err.Error()}
	}
	return AudioStatus{OK: true}
}

// errNoAudio 是音频服务不可用时给用户看的错误（开始翻译、刷新列表时）。原始原因在界面顶部的提示里。
func errNoAudio(err error) error {
	log.Printf("音频服务不可用：%v", err)
	return errors.New("音频服务不可用（PipeWire / PulseAudio 没有运行或连不上），连上后会自动恢复，请稍后再试")
}

// Programs 列出正在发声的程序。
func (s *VoxService) Programs() ([]audio.Program, error) {
	if err := s.sys.Status(); err != nil {
		return nil, errNoAudio(err)
	}
	ps, err := s.sys.Programs()
	if err != nil {
		return nil, err
	}
	return append(ps, s.pluginPrograms()...), nil
}

// Microphones 列出麦克风。
func (s *VoxService) Microphones() ([]audio.Device, error) {
	if err := s.sys.Status(); err != nil {
		return nil, errNoAudio(err)
	}
	ds, err := s.sys.Microphones()
	if err != nil {
		return nil, err
	}
	return append(ds, s.pluginDevices()...), nil
}

// Start 启动一条流水线。同一种流水线同时只能有一条。
func (s *VoxService) Start(cfg pipeline.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tenant == nil {
		return pipeline.ErrNoModel
	}
	if _, ok := s.running[cfg.Kind]; ok {
		return errors.New("已经在运行")
	}
	if err := s.sys.Status(); err != nil {
		return errNoAudio(err)
	}
	p, err := pipeline.Start(s.sys, s.tenant, pipeline.Models(s.tenant, s.entries), cfg, pipeline.Callbacks{
		Status: func(st pipeline.Status) { s.app.Event.Emit(eventStatus, st) },
		Caption: func(c pipeline.Caption) {
			if s.rec != nil {
				s.rec.Record(string(c.Kind), c.Caption)
			}
			s.feedVRChat(c)
			s.publishCaption(c.Kind, c.Caption)
		},
		MachineName: s.machineName,
		PluginInput: s.pluginInput,
	})
	if errors.Is(err, audio.ErrDisconnected) { // 刚好在检查之后断开
		return errNoAudio(err)
	}
	if err != nil {
		return err
	}
	s.running[cfg.Kind] = p
	// 流水线可能自己因错误退出；退出后从表里摘掉，界面才能再次点"开始"。
	go func() {
		<-p.Done()
		s.mu.Lock()
		if s.running[cfg.Kind] == p {
			delete(s.running, cfg.Kind)
		}
		s.mu.Unlock()
	}()
	return nil
}

// Stop 停止一条流水线（没在运行则什么都不做）。
func (s *VoxService) Stop(kind pipeline.Kind) {
	s.mu.Lock()
	p := s.running[kind]
	s.mu.Unlock()
	if p != nil {
		p.Stop() // 不持锁等待：Stop 里会等会话收尾，期间状态回调还要用到 app
	}
}
