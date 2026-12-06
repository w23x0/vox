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
	"github.com/w23x0/Vox/app/borrow"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
	nodedrv "github.com/w23x0/Vox/drivers/node" // 也注册了 node driver：借来的机器靠它当上游
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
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

	mu      sync.Mutex
	vendors []pipeline.Vendor    // 编进来的厂商（driver 报上来的），启动时定下
	keys    map[string]vendorKey // 按 Vendor.ID，只有填了的
	tenant  *engine.Tenant       // 一把密钥都没有、也没借别的机器时为 nil
	borrow  *borrow.Store        // 借来的机器（borrow.go）；名单文件读不出来时为 nil
	bErr    string               // 名单读不出来的原因
	running map[pipeline.Kind]*pipeline.Pipeline

	api apiState // App 开的内核接口（api.go）

	caps    *node.Captions // 字幕流和听的人（listeners.go），启动时定下；开不起来时为 nil
	capsErr string

	ov  overlayState // 悬浮字幕窗（overlay.go）
	hk  hotkeyState  // 全局热键（hotkeys.go）
	vrc vrchatState  // VRChat 聊天框输出（vrchat.go）

	rec     *captionfeed.Recorder // 命令行 -record：录字幕快照（开发用），nil = 不录
	ovStats bool                  // 命令行 -overlay-stats：悬浮窗页面统计帧率并写日志（开发用）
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
	s.vendors = pipeline.Vendors()
	s.keys = map[string]vendorKey{}
	for _, v := range s.vendors {
		if k, src := loadKey(v); k != "" {
			s.keys[v.ID] = vendorKey{key: k, source: src}
		}
	}
	s.loadBorrow()
	if err := s.rebuild(); err != nil {
		return err
	}
	s.loadCaptions() // 在接口之前：接口也挂字幕流（/v1/captions）
	s.startAPI()     // 开不起来只在「接口」页提示，不影响翻译
	return nil
}

// ServiceShutdown 在退出时调用（关窗口、Ctrl+C、SIGTERM 都会走到）：停流水线、关内核、卸载虚拟麦克风。
func (s *VoxService) ServiceShutdown() error {
	defer s.closeVRChat() // 关掉亮着的 typing 指示
	defer s.closeHotkeys()
	defer s.closeCaptions() // 在接口关掉之后：defer 倒序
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

// vendorKey 是一家厂商的密钥和它的来源。
type vendorKey struct{ key, source string }

// rebuild 按当前的各家密钥和借来的机器重建内核租户：每家的预设都变成 profile，借来的机器的模型由内核
// 和本机同名的合成路线（drivers/node.Merge）。调用方保证没有会话在用旧租户，或者接受它们被打断。
// 一把密钥都没有、也没借机器时没有租户。
func (s *VoxService) rebuild() error {
	if s.tenant != nil {
		s.tenant.Close()
		s.tenant = nil
	}
	keys := map[string]string{}
	for id, k := range s.keys {
		keys[id] = k.key
	}
	profiles := pipeline.Profiles(keys)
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
	if len(profiles) == 0 {
		return nil
	}
	t, err := s.eng.AddTenant(engine.TenantConfig{ID: tenantID, Profiles: profiles, MyMachines: mine})
	if err != nil {
		return err
	}
	s.tenant = t
	return nil
}

// Options 是界面下拉框用的语种显示名（和厂商无关，哪个模型支持哪些语种见 Models）。
type Options struct {
	Languages []pipeline.Language `json:"languages"`
}

func (s *VoxService) Options() Options {
	return Options{Languages: pipeline.Languages}
}

// Models 列出能做实时翻译的模型：内核报上来的能力，加上没填密钥、暂时用不了的（附原因）。
func (s *VoxService) Models() []pipeline.Model {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pipeline.Models(s.tenant)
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

// VendorKey 是一家厂商的密钥状态。只说有没有、来自哪里，不回传密钥本身。
type VendorKey struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Set    bool   `json:"set"`
	Source string `json:"source"` // "keyring" | "env" | ""
}

// Keys 列出各家厂商的密钥状态。
func (s *VoxService) Keys() []VendorKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keysLocked()
}

func (s *VoxService) keysLocked() []VendorKey {
	out := make([]VendorKey, 0, len(s.vendors))
	for _, v := range s.vendors {
		k := s.keys[v.ID]
		out = append(out, VendorKey{ID: v.ID, Name: v.Name, Set: k.key != "", Source: k.source})
	}
	return out
}

func (s *VoxService) vendor(id string) (pipeline.Vendor, error) {
	for _, v := range s.vendors {
		if v.ID == id {
			return v, nil
		}
	}
	return pipeline.Vendor{}, fmt.Errorf("没有厂商 %q", id)
}

// busyLocked 说明为什么现在不能换密钥、改借来的机器（what 是要做的事）：都要重建租户，会打断所有正在用模型的会话，
// 包括从接口进来的。
func (s *VoxService) busyLocked(what string) error {
	if len(s.running) > 0 {
		return errors.New("请先停止翻译再" + what)
	}
	if s.tenant != nil {
		if n := len(s.tenant.Sessions()); n > 0 {
			return fmt.Errorf("还有 %d 个通过接口进来的会话在用模型，等它们结束再%s", n, what)
		}
	}
	return nil
}

// SaveKey 把一家厂商的密钥写进系统钥匙串并立即生效。
func (s *VoxService) SaveKey(vendor, key string) ([]VendorKey, error) {
	key = strings.TrimSpace(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.vendor(vendor)
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked("更换密钥"); err != nil {
		return nil, err
	}
	if err := saveKey(v, key); err != nil {
		return nil, fmt.Errorf("写入系统钥匙串失败：%w", err)
	}
	old, had := s.keys[v.ID]
	s.keys[v.ID] = vendorKey{key: key, source: keyFromKeyring}
	if err := s.rebuild(); err != nil {
		// 新密钥让租户建不起来（不该发生：driver 打开时只检查有没有密钥），退回旧的，免得别家也跟着用不了。
		if had {
			s.keys[v.ID] = old
		} else {
			delete(s.keys, v.ID)
		}
		_ = s.rebuild()
		return nil, err
	}
	return s.keysLocked(), nil
}

// DeleteKey 删掉一家厂商存在钥匙串里的密钥。来自环境变量的删不掉（重启后还会读到），界面不给删。
func (s *VoxService) DeleteKey(vendor string) ([]VendorKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.vendor(vendor)
	if err != nil {
		return nil, err
	}
	if err := s.busyLocked("更换密钥"); err != nil {
		return nil, err
	}
	if err := deleteKey(v); err != nil {
		return nil, fmt.Errorf("从系统钥匙串删除失败：%w", err)
	}
	delete(s.keys, v.ID)
	if k, src := loadKey(v); k != "" { // 环境变量里还有
		s.keys[v.ID] = vendorKey{key: k, source: src}
	}
	if err := s.rebuild(); err != nil {
		return nil, err
	}
	return s.keysLocked(), nil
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
	cfg.Delivery = nil
	if cfg.Deliver {
		d, err := s.delivery()
		if err != nil {
			return err
		}
		cfg.Delivery = d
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
		MachineName: s.machineName,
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
