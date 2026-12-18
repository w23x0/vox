package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/w23x0/Vox/app/plugin"
)

// 语音输入的页面和插件页面走同一套接口：同样装在沙盒里，用同样的 viewData 和 viewEvent。
// 接口不够用时这里先发现。唯一的不同是页面文件随窗口打包，不经 viewBundle 提供。

const dictationPageID = "vox.dictation"

// 页面一次最多显示这么多条，更早的用搜索找。
const dictationPageHistory = 200

// dictationPageValue 是交给页面的完整状态。
type dictationPageValue struct {
	Dictation DictationStatus `json:"dictation"`
	Hotkey    HotkeyState     `json:"hotkey"`
	Mode      string          `json:"hotkeyMode"`
	Model     string          `json:"model"` // 空 = 还没选模型
	Query     string          `json:"query"`
	History   HistoryPage     `json:"history"`
	Problem   string          `json:"problem,omitempty"`
}

// dictationPageEvent 是页面发来的操作，一次只填一项。
type dictationPageEvent struct {
	Record string  `json:"record"` // start / stop / cancel
	Retry  bool    `json:"retry"`
	Copy   string  `json:"copy"`
	Delete string  `json:"delete"`
	Query  *string `json:"query"`
}

type dictationPage struct {
	mu      sync.Mutex
	wake    chan struct{}
	stale   bool // 历史要重新读
	query   string
	problem string
	actions chan dictationPageEvent
}

func (p *dictationPage) changed(event string) {
	if p.wake == nil || event != "dictation" && event != "history" && event != "changed" {
		return
	}
	p.mu.Lock()
	p.stale = p.stale || event == "history"
	p.mu.Unlock()
	p.signal()
}

func (p *dictationPage) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (c *Core) addDictationPage() {
	c.page = dictationPage{wake: make(chan struct{}, 1), stale: true, actions: make(chan dictationPageEvent, 16)}
	m := plugin.Manifest{Version: plugin.Version, ID: dictationPageID, Name: "dictate",
		Description: "按热键说话，文字进当前窗口。",
		Views:       []plugin.View{{ID: "main", Name: "dictate", HTML: "dictation.html", CSS: "dictation.css", Script: "dictation.js"}}}
	c.plugins.addBuiltin(m, c.dictationPageEvent)
}

// 在宿主锁内调用，只排队。
func (c *Core) dictationPageEvent(_ string, value json.RawMessage) error {
	var e dictationPageEvent
	if err := decode(value, &e); err != nil {
		return errors.New("dictate 页发来了无法识别的操作")
	}
	select {
	case c.page.actions <- e:
		return nil
	default:
		return errors.New("操作太快，请稍后再试")
	}
}

func (c *Core) runDictationPage() {
	var history HistoryPage
	c.page.signal()
	for {
		select {
		case <-c.ctx.Done():
			return
		case e := <-c.page.actions:
			err := c.dictationPageAction(e)
			c.page.mu.Lock()
			c.page.problem = ""
			if err != nil {
				c.page.problem = err.Error()
			}
			c.page.mu.Unlock()
		case <-c.page.wake:
		}
		// 录音时电平约每 100 ms 一次，只有历史变了才重新读文件。
		c.page.mu.Lock()
		stale, query, problem := c.page.stale, c.page.query, c.page.problem
		c.page.stale = false
		c.page.mu.Unlock()
		if stale {
			history = c.history.List(query, dictationPageHistory)
		}
		st, err := c.settings.get()
		if err != nil && problem == "" {
			problem = err.Error()
		}
		c.plugins.setBuiltinView(dictationPageID, "main", dictationPageValue{
			Dictation: c.dictationStatus(), Hotkey: c.Hotkey(), Mode: st.HotkeyMode, Model: st.Model,
			Query: query, History: history, Problem: problem,
		})
	}
}

func (c *Core) dictationPageAction(e dictationPageEvent) error {
	reload := func() {
		c.page.mu.Lock()
		c.page.stale = true
		c.page.mu.Unlock()
	}
	switch {
	case e.Record == "start":
		return c.StartRecording(SourceWindow)
	case e.Record == "stop":
		c.StopRecording()
	case e.Record == "cancel":
		c.CancelDictation()
	case e.Record != "":
		return errors.New("录音操作只能是 start、stop 或 cancel")
	case e.Retry:
		return c.Retry(SourceWindow)
	case e.Copy != "":
		return c.CopyHistory(e.Copy)
	case e.Delete != "":
		defer reload()
		return c.history.Delete(e.Delete)
	case e.Query != nil:
		c.page.mu.Lock()
		c.page.query = *e.Query
		c.page.mu.Unlock()
		reload()
	default:
		return errors.New("dictate 页没有说明要做什么")
	}
	return nil
}

// addBuiltin 登记 Vox 自带的页面。它没有子进程，也不写进插件配置。
func (h *pluginHost) addBuiltin(m plugin.Manifest, event func(string, json.RawMessage) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := &installed{manifest: m, config: pluginConfig{Enabled: true, Values: map[string]string{}}, builtin: event}
	ctx, cancel := context.WithCancel(h.ctx)
	p.run = &process{p: p, instance: h.number(), ctx: ctx, cancel: cancel, ready: true,
		inputs: map[string]*liveStream{}, requests: map[string]*subscription{}}
	p.run.initViews(nil)
	h.plugins[m.ID] = p
}

func (h *pluginHost) setBuiltinView(id, view string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.plugins[id]; p != nil && p.run != nil && !h.closed {
		v := p.run.views[view]
		v.value = raw
		v.revision++
		h.signal()
	}
}
