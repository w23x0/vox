package desktop

import (
	"encoding/json"
	"errors"
	"sync"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/app/screen"
)

// 屏幕字幕是 App 提供的一个去向：插件的需求写明送到屏幕，内容就直接从这里显示，不绕回插件。
// 几个插件共用一个窗口。有人用时才开，没人用就关。

// screenConfig 随插件配置一起保存。
type screenConfig struct {
	Place  *screen.Place `json:"place,omitempty"`
	Hotkey bool          `json:"hotkey,omitempty"` // 用全局热键切换点得穿和点得到
}

// ScreenState 是窗口设置页要看的。
type ScreenState struct {
	Grab    bool        `json:"grab"` // 点得到：能拖动、往回翻
	Problem string      `json:"problem,omitempty"`
	Hotkey  HotkeyState `json:"hotkey"`
}

type screenHost struct {
	program string
	wake    chan struct{}

	mu      sync.Mutex
	grab    bool
	problem string
}

const (
	screenAction = "captions"
	screenHotkey = appOwner + "/" + screenAction
)

func (s *screenHost) changed() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// screenChanged 在送到屏幕的内容或来源变了时调用。
func (h *pluginHost) screenChanged(sub *subscription) {
	if sub.port.To == plugin.Screen && h.core != nil {
		h.core.screen.changed()
	}
}

// screenView 给出现在要显示的全部字幕。没有插件在用、也没在调位置时 wanted 为假。
func (c *Core) screenView() (v screen.View, wanted bool) {
	c.screen.mu.Lock()
	v.Grab = c.screen.grab
	c.screen.mu.Unlock()
	h := c.plugins
	h.mu.Lock()
	defer h.mu.Unlock()
	v.Place = screen.Bottom
	if h.screen.Place != nil {
		v.Place = *h.screen.Place
	}
	shown := map[uint64]bool{}
	for _, id := range sortedKeys(h.plugins) {
		r := h.plugins[id].run
		if r == nil {
			continue
		}
		for _, key := range sortedKeys(r.requests) {
			sub := r.requests[key]
			s := h.streams[sub.stream]
			if sub.port.To != plugin.Screen || s == nil || shown[s.ID] {
				continue
			}
			shown[s.ID] = true
			lines := make([]json.RawMessage, len(s.lines))
			for i, line := range s.lines {
				lines[i] = line.Value
			}
			v.Streams = append(v.Streams, screen.Stream{ID: s.ID, Speaker: s.Speaker, Lines: lines})
		}
	}
	return v, v.Grab || len(v.Streams) != 0
}

// runScreen 按需开关窗口。只有这一个协程写窗口，写之前现取内容，所以来得再快也不会积压。
func (c *Core) runScreen() {
	var w *screen.Window
	defer func() {
		if w != nil {
			w.Close()
		}
	}()
	for {
		var gone <-chan struct{}
		if w != nil {
			gone = w.Done()
		}
		select {
		case <-c.ctx.Done():
			return
		case <-gone:
			c.screenFailed(w.Err())
			w = nil
			continue
		case <-c.screen.wake:
		}
		v, wanted := c.screenView()
		if !wanted {
			if w != nil {
				w.Close()
				w = nil
			}
			continue
		}
		if w == nil {
			var err error
			if w, err = screen.Open(c.ctx, c.screen.program, c.moveScreen); err != nil {
				w = nil
				c.screenFailed(err)
				continue
			}
			c.screenProblem("")
			v, _ = c.screenView() // 打开要一会儿，用最新的
		}
		if err := w.Show(v); err != nil {
			c.screenFailed(err)
			w = nil
		}
	}
}

func (c *Core) screenProblem(problem string) {
	c.screen.mu.Lock()
	same := c.screen.problem == problem
	c.screen.problem = problem
	c.screen.mu.Unlock()
	if !same {
		c.emit("changed", nil)
	}
}

// screenFailed 显示不了时停掉所有送到屏幕的内容，不为没人看得见的字幕继续花翻译的钱。
func (c *Core) screenFailed(err error) {
	if c.ctx.Err() != nil {
		return
	}
	c.screen.mu.Lock()
	c.screen.grab = false
	c.screen.mu.Unlock()
	h := c.plugins
	h.mu.Lock()
	for _, p := range h.plugins {
		if p.run == nil {
			continue
		}
		for _, sub := range p.run.requests {
			if sub.port.To == plugin.Screen && sub.stream != 0 {
				h.unbind(p.run, sub)
				sub.problem = err.Error()
			}
		}
	}
	h.signal()
	h.mu.Unlock()
	c.screenProblem(err.Error())
	c.emit("changed", nil)
}

// moveScreen 记住用户拖到的位置。
func (c *Core) moveScreen(p screen.Place) {
	h := c.plugins
	h.mu.Lock()
	h.screen.Place = &p
	_ = h.save() // 写不进去也只是下次回到原处
	h.mu.Unlock()
}

// SetScreenGrab 切换字幕点得到还是点得穿。
func (c *Core) SetScreenGrab(on bool) {
	c.screen.mu.Lock()
	same := c.screen.grab == on
	c.screen.grab = on
	c.screen.mu.Unlock()
	if !same {
		c.screen.changed()
		c.emit("changed", nil)
	}
}

func (c *Core) screenState() ScreenState {
	c.screen.mu.Lock()
	defer c.screen.mu.Unlock()
	return ScreenState{Grab: c.screen.grab, Problem: c.screen.problem, Hotkey: c.hk.status(screenHotkey)}
}

func (c *Core) toggleScreen() {
	c.screen.mu.Lock()
	on := !c.screen.grab
	c.screen.mu.Unlock()
	c.SetScreenGrab(on)
}

// SetScreenHotkey 开关切换用的全局热键。开的时候桌面会弹对话框让用户选键，结果从状态里看。
func (c *Core) SetScreenHotkey(on bool) error {
	h := c.plugins
	h.mu.Lock()
	old := h.screen.Hotkey
	h.screen.Hotkey = on
	err := h.save()
	if err != nil {
		h.screen.Hotkey = old
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	go c.enableScreenHotkey(on)
	return nil
}

func (c *Core) enableScreenHotkey(on bool) {
	if _, err := c.hk.enable(screenHotkey, on); err != nil && c.ctx.Err() == nil {
		// 用户取消了，下次启动不再弹。
		h := c.plugins
		h.mu.Lock()
		h.screen.Hotkey = false
		_ = h.save()
		h.mu.Unlock()
	}
	c.emit("changed", nil)
}

func (c *Core) startScreen() {
	_, _ = c.hk.register(appOwner, screenAction, "移动屏幕字幕")
	go c.runScreen()
	h := c.plugins
	h.mu.Lock()
	on := h.screen.Hotkey
	h.mu.Unlock()
	if on {
		go c.enableScreenHotkey(true)
	}
}

func (c *Core) screenCall(method string, params json.RawMessage) (any, error) {
	var p struct {
		On *bool `json:"on"`
	}
	if err := decode(params, &p); err != nil || p.On == nil {
		return nil, errors.New(method + " 需要参数 {\"on\": true|false}")
	}
	if method == "setScreenGrab" {
		c.SetScreenGrab(*p.On)
	} else if err := c.SetScreenHotkey(*p.On); err != nil {
		return nil, err
	}
	return c.State(), nil
}
