package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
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
	application.RegisterEvent[pipeline.Caption](eventCaption)
	application.RegisterEvent[AudioStatus](eventAudio)
}

// VoxService 是暴露给前端的全部方法（Wails 把导出方法生成成 TS 函数）。
// 它持有进程内嵌的内核（engine）和音频系统，前端只拿到列表、状态和字幕，碰不到密钥。
type VoxService struct {
	app *application.App

	sys *audio.System
	eng *engine.Engine

	mu        sync.Mutex
	tenant    *engine.Tenant // 没有密钥时为 nil
	keySource string
	running   map[pipeline.Kind]*pipeline.Pipeline

	ov  overlayState // 悬浮字幕窗（overlay.go）
	hk  hotkeyState  // 全局热键（hotkeys.go）
	vrc vrchatState  // VRChat 聊天框输出（vrchat.go）

	rec *captionfeed.Recorder // 命令行 -record：录字幕快照（开发用），nil = 不录
}

// ServiceStartup 在窗口出现前由 Wails 调用。
//
// 音频服务（PipeWire / PulseAudio）连不上不算启动失败：窗口照常出来，界面提示「音频服务不可用」，
// audio 层在后台一直重连，连上后通过 audio 事件告诉界面。
func (s *VoxService) ServiceStartup(ctx context.Context, _ application.ServiceOptions) error {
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
	key, src := loadKey()
	if key != "" {
		if err := s.setKey(key, src); err != nil {
			return err
		}
	}
	return nil
}

// ServiceShutdown 在退出时调用（关窗口、Ctrl+C、SIGTERM 都会走到）：停流水线、关内核、卸载虚拟麦克风。
func (s *VoxService) ServiceShutdown() error {
	defer s.closeVRChat() // 关掉亮着的 typing 指示
	defer s.closeHotkeys()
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

// setKey 用新密钥重建内核租户。调用方需保证没有流水线在跑（或持有 mu 的场景下自行判断）。
func (s *VoxService) setKey(key, source string) error {
	if s.tenant != nil {
		s.tenant.Close()
		s.tenant = nil
	}
	t, err := s.eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: pipeline.Profiles(key)})
	if err != nil {
		return err
	}
	s.tenant, s.keySource = t, source
	return nil
}

// Options 是界面下拉框的静态选项。
type Options struct {
	Sources []pipeline.Language `json:"sources"`
	Targets []pipeline.Language `json:"targets"`
}

func (s *VoxService) Options() Options {
	return Options{Sources: pipeline.SourceLanguages, Targets: pipeline.TargetLanguages}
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
	return s.sys.Programs()
}

// Microphones 列出麦克风。
func (s *VoxService) Microphones() ([]audio.Device, error) {
	if err := s.sys.Status(); err != nil {
		return nil, errNoAudio(err)
	}
	return s.sys.Microphones()
}

// KeyStatus 告诉界面密钥是否已设置、来自哪里。
type KeyStatus struct {
	Set    bool   `json:"set"`
	Source string `json:"source"` // "keyring" | "env" | ""
}

func (s *VoxService) KeyStatus() KeyStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return KeyStatus{Set: s.tenant != nil, Source: s.keySource}
}

// SaveKey 把密钥写进系统钥匙串并立即生效。翻译进行中不允许换密钥：换密钥要重建租户，会打断正在跑的会话。
func (s *VoxService) SaveKey(key string) (KeyStatus, error) {
	key = strings.TrimSpace(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.running) > 0 {
		return KeyStatus{}, errors.New("请先停止翻译再更换密钥")
	}
	if err := saveKey(key); err != nil {
		return KeyStatus{}, fmt.Errorf("写入系统钥匙串失败：%w", err)
	}
	if err := s.setKey(key, keyFromKeyring); err != nil {
		return KeyStatus{}, err
	}
	return KeyStatus{Set: true, Source: keyFromKeyring}, nil
}

// Start 启动一条流水线。同一种流水线同时只能有一条。
func (s *VoxService) Start(cfg pipeline.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tenant == nil {
		return errors.New("请先填写阿里云百炼 API Key")
	}
	if _, ok := s.running[cfg.Kind]; ok {
		return errors.New("已经在运行")
	}
	if err := s.sys.Status(); err != nil {
		return errNoAudio(err)
	}
	p, err := pipeline.Start(s.sys, s.tenant, cfg, pipeline.Callbacks{
		Status: func(st pipeline.Status) { s.app.Event.Emit(eventStatus, st) },
		Caption: func(c pipeline.Caption) {
			if s.rec != nil {
				s.rec.Record(string(c.Kind), c.Caption)
			}
			s.feedVRChat(c)
			s.app.Event.Emit(eventCaption, c)
		},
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
