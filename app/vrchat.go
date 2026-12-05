package main

import (
	"sync"
	"sync/atomic"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/vrchat"
)

// VRChat 聊天框输出（实现和协议说明在 app/vrchat）：把字幕经 OSC 发进 VRChat 头顶的聊天框。
// 设置和悬浮字幕一样存在前端，主窗口加载时推一次过来，之后每改一项推一次。

// vrchatState 是 VoxService 里 VRChat 输出的状态。mu 只串行化设置变更（其间可能要解析主机名）；
// 流水线回调经 box 原子读取当前输出，不碰这把锁，设置变更再慢也卡不住字幕。
type vrchatState struct {
	mu  sync.Mutex
	cfg vrchat.Config
	box atomic.Pointer[vrchat.Chatbox] // nil = 关闭
}

// DefaultVRChatConfig 返回默认设置（关闭；本机 9000；只发「说出去」），界面第一次加载时用。
func (s *VoxService) DefaultVRChatConfig() vrchat.Config { return vrchat.DefaultConfig() }

// SetVRChat 应用设置，返回实际生效的设置（空地址/端口补成默认值）。
// 地址或端口无效时返回错误，输出保持关闭。
func (s *VoxService) SetVRChat(cfg vrchat.Config) (vrchat.Config, error) {
	cfg = cfg.Normalize()
	s.vrc.mu.Lock()
	defer s.vrc.mu.Unlock()
	box := s.vrc.box.Load()
	if box != nil && (!cfg.Enabled || cfg.Addr() != s.vrc.cfg.Addr()) {
		s.vrc.box.Store(nil)
		box.Close()
		box = nil
	}
	s.vrc.cfg = cfg
	if !cfg.Enabled {
		return cfg, nil
	}
	if box != nil {
		box.SetStreams(cfg.Streams()...)
		return cfg, nil
	}
	err := cfg.Validate()
	if err == nil {
		box, err = vrchat.Dial(cfg.Addr(), vrchat.DefaultTiming, cfg.Streams()...)
	}
	if err != nil {
		s.vrc.cfg.Enabled = false
		return s.vrc.cfg, err
	}
	s.vrc.box.Store(box)
	return cfg, nil
}

// feedVRChat 把一条字幕交给聊天框输出（没开就什么都不做）。不阻塞，在流水线回调里直接调用。
func (s *VoxService) feedVRChat(c pipeline.Caption) {
	if box := s.vrc.box.Load(); box != nil { // Close 之后的 Feed 是空操作，和设置变更并发也安全
		box.Feed(string(c.Kind), c.Caption)
	}
}

// closeVRChat 在退出时调用：关掉亮着的 typing 指示。
func (s *VoxService) closeVRChat() {
	s.vrc.mu.Lock()
	defer s.vrc.mu.Unlock()
	if box := s.vrc.box.Swap(nil); box != nil {
		box.Close()
	}
}
