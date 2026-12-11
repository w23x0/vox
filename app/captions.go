package main

import (
	"encoding/json"
	"log"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/captionbus"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/pluginapi"
	"github.com/w23x0/Vox/contract"
)

// 外壳里的字幕只有一份：流水线、回放、插件推来的字幕都进字幕总线（app/captionbus），
// 悬浮窗、主窗口、本机字幕页、插件都从那里取。悬浮窗和主窗口经 Wails 事件接（不依赖本机接口开没开），
// 本机字幕页和插件经本机接口的 /v1/plugin/captions 接（app/pluginapi），两边是同一份数据、同一种格式（captionfeed 快照）。

const (
	eventDisplay     = "display"     // 显示设置（样式 + 隐藏的路）变了
	eventPluginLinks = "pluginLinks" // 接到流水线上的插件（输出、输入）变了
)

func init() {
	application.RegisterEvent[captionbus.Display](eventDisplay)
	application.RegisterEvent[PluginLinks](eventPluginLinks)
}

// captionState 是 VoxService 里的字幕总线和插件输入登记处。第一次用到时建（测试里的零值 VoxService 也能用）。
type captionState struct {
	once   sync.Once
	bus    *captionbus.Bus
	inputs *pluginapi.Inputs
}

// shellStreams 是外壳自己的路（两条流水线和配对的节点说的话），插件只能订阅、不能往里推。
var shellStreams = []string{string(pipeline.Listen), string(pipeline.Speak), pairingStream}

func (s *VoxService) captions() *captionState {
	c := &s.cap
	c.once.Do(func() {
		c.bus = captionbus.New()
		c.inputs = &pluginapi.Inputs{}
		c.bus.OnChange(s.emitPluginLinks)
		c.inputs.OnChange(s.emitPluginLinks)
	})
	return c
}

// startCaptionBridge 把总线上的显示设置和字幕转成 Wails 事件，给悬浮窗和主窗口。应用启动时调一次。
func (s *VoxService) startCaptionBridge() {
	sub := s.captions().bus.Subscribe("", nil, 4096)
	go func() {
		for {
			select {
			case <-sub.Done(): // 界面那边卡住太久才会走到这里：重新订阅，丢掉的只是中间几条
				log.Printf("字幕：转给界面的订阅跟不上，重新订阅")
				s.startCaptionBridge()
				return
			case m := <-sub.C():
				if m.Display != nil {
					s.app.Event.Emit(eventDisplay, *m.Display)
				} else {
					s.app.Event.Emit(eventCaption, *m.Caption)
				}
			}
		}
	}()
}

// publishCaption 把流水线（或回放）的一条字幕发进总线。
func (s *VoxService) publishCaption(kind pipeline.Kind, c contract.Caption) {
	s.captions().bus.Publish(captionfeed.Snapshot{Stream: string(kind), ID: c.ID, Role: c.Role, Ref: c.Ref, Text: c.Text, Final: c.Final})
}

// setDisplay 按悬浮字幕的设置更新所有显示出口共用的显示设置：样式，加上没勾「我说的也显示」时藏起 speak。
func (s *VoxService) setDisplay(cfg OverlayConfig) {
	b, err := json.Marshal(cfg.Style)
	if err != nil {
		log.Printf("字幕样式：%v", err)
		return
	}
	d := captionbus.Display{Style: b}
	if !cfg.IncludeSpeak {
		d.Hidden = []string{string(pipeline.Speak)}
	}
	s.captions().bus.SetDisplay(d)
}

// CaptionDisplay 返回当前的显示设置，悬浮窗页面加载时用（之后跟着 display 事件更新）。
func (s *VoxService) CaptionDisplay() captionbus.Display { return s.captions().bus.Display() }

// PluginLinks 是接到流水线上的插件：订阅了字幕的（输出），和能当声音输入的。
type PluginLinks struct {
	Outputs []captionbus.Info `json:"outputs"`
	Inputs  []string          `json:"inputs"`
}

// PluginLinks 返回当前接着的插件，主界面的流水线面板用。
func (s *VoxService) PluginLinks() PluginLinks {
	c := s.captions()
	return PluginLinks{Outputs: c.bus.Subscribers(), Inputs: nonNil(c.inputs.Names())}
}

func (s *VoxService) emitPluginLinks() {
	if s.app != nil {
		s.app.Event.Emit(eventPluginLinks, s.PluginLinks())
	}
}

// pluginInput 给流水线打开插件输入（pipeline.Callbacks.PluginInput）。
func (s *VoxService) pluginInput(name string, rate int, onData func([]byte)) (pipeline.Source, error) {
	src, err := s.captions().inputs.Open(name, rate, onData)
	if err != nil {
		return nil, err
	}
	return src, nil
}

// pluginPrograms 把连着的插件输入列成「程序」/「麦克风」下拉框里的选项（ID 带 plugin: 前缀）。
func (s *VoxService) pluginPrograms() []audio.Program {
	var out []audio.Program
	for _, n := range s.captions().inputs.Names() {
		out = append(out, audio.Program{ID: pipeline.PluginInputPrefix + n, Name: "插件：" + n, Detail: "插件送来的声音"})
	}
	return out
}

func (s *VoxService) pluginDevices() []audio.Device {
	var out []audio.Device
	for _, p := range s.pluginPrograms() {
		out = append(out, audio.Device{ID: p.ID, Name: p.Name})
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
