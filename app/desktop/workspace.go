package desktop

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
)

type Workspace struct {
	Revision uint64        `json:"revision"`
	Paused   bool          `json:"paused"`
	Problem  string        `json:"problem,omitempty"`
	Plugins  []PluginState `json:"plugins"`
	Streams  []StreamInfo  `json:"streams"`
	Overlay  OverlayState  `json:"overlay"`
}
type PluginState struct {
	Manifest plugin.Manifest   `json:"manifest"`
	Enabled  bool              `json:"enabled"`
	Running  bool              `json:"running"`
	Ready    bool              `json:"ready"`
	Problem  string            `json:"problem,omitempty"`
	Status   string            `json:"status,omitempty"`
	Settings map[string]string `json:"settings"`
	Page     *plugin.Page      `json:"page,omitempty"`
	Requests []RequestInfo     `json:"requests"`
}
type OverlayState struct {
	Stream uint64             `json:"stream"`
	Name   string             `json:"name"`
	Lines  []contract.Caption `json:"lines"`
}

func (h *pluginHost) snapshot() Workspace {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := Workspace{Revision: h.revision, Paused: h.paused, Problem: h.problem, Overlay: h.overlayLocked(), Plugins: []PluginState{}, Streams: []StreamInfo{}}
	for _, id := range sortedKeys(h.plugins) {
		p := h.plugins[id]
		st := PluginState{Manifest: p.manifest, Enabled: p.config.Enabled, Problem: p.problem, Settings: maps.Clone(p.config.Values), Requests: []RequestInfo{}}
		if r := p.run; r != nil {
			st.Ready, st.Running, st.Status, st.Page = r.ready, true, r.status, r.page
			for _, key := range sortedKeys(r.requests) {
				sub := r.requests[key]
				st.Requests = append(st.Requests, RequestInfo{sub.port, sub.language, sub.target, sub.revision, sub.stream})
			}
		}
		w.Plugins = append(w.Plugins, st)
	}
	for _, key := range sortedKeys(h.streams) {
		w.Streams = append(w.Streams, h.streams[key].StreamInfo)
	}
	return w
}

func (h *pluginHost) action(id, action, value string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.plugins[id]
	if p == nil || p.run == nil || p.run.page == nil {
		return errors.New("插件页面已关闭")
	}
	for _, a := range p.run.page.Actions {
		if a.ID == action && (a.Input != "" || value == "") && len(value) <= 16384 {
			b, _ := json.Marshal(value)
			h.queue(p.run, delivery{msg: plugin.Message{Op: "action", ID: action, Value: b}})
			return nil
		}
	}
	return errors.New("页面已改变或操作无效")
}

func (c *Core) workspaceCall(method string, params json.RawMessage) (any, error) {
	h := c.plugins
	var err error
	switch method {
	case "workspace":
		err = decode(params, &struct{}{})
	case "installPlugin":
		var p struct{ Path string }
		if err = decode(params, &p); err == nil {
			_, err = h.install(p.Path)
		}
	case "enablePlugin":
		var p struct {
			ID      string
			Enabled *bool
		}
		if err = decode(params, &p); err == nil {
			if p.Enabled == nil {
				return nil, errors.New("缺少启用状态")
			}
			err = h.configure(p.ID, p.Enabled, nil, false)
		}
	case "configurePlugin":
		var p struct {
			ID       string
			Settings map[string]string
		}
		if err = decode(params, &p); err == nil {
			if p.Settings == nil {
				return nil, errors.New("缺少插件设置")
			}
			err = h.configure(p.ID, nil, p.Settings, false)
		}
	case "removePlugin":
		var p struct{ ID string }
		if err = decode(params, &p); err == nil {
			err = h.configure(p.ID, nil, nil, true)
		}
	case "pluginAction":
		var p struct{ ID, Action, Value string }
		if err = decode(params, &p); err == nil {
			err = h.action(p.ID, p.Action, p.Value)
		}
	case "bindOutput":
		var p struct {
			ID, Port         string
			Revision, Stream uint64
		}
		if err = decode(params, &p); err == nil {
			err = h.bind(p.ID, p.Port, p.Revision, p.Stream)
		}
	case "pauseSending":
		var p struct{ Paused *bool }
		if err = decode(params, &p); err == nil {
			if p.Paused == nil {
				return nil, errors.New("缺少暂停状态")
			}
			err = h.pause(*p.Paused)
		}
	case "collaborationMic":
		var p struct{ Enabled *bool }
		if err = decode(params, &p); err == nil {
			if p.Enabled == nil {
				return nil, errors.New("缺少麦克风状态")
			}
			err = c.setCollaborationMic(*p.Enabled)
		}
	case "dismissOverlay":
		var p struct{ Stream uint64 }
		if err = decode(params, &p); err == nil {
			c.DismissOverlay(p.Stream)
		}
	case "setOverlay":
		var p struct{ Stream uint64 }
		if err = decode(params, &p); err == nil {
			err = h.setOverlay(p.Stream)
		}
	}
	if err != nil {
		return nil, err
	}
	return h.snapshot(), nil
}

// DismissOverlay 只由关闭当前悬浮窗触发。旧窗口迟到的关闭事件不能清掉下一场的字幕。
func (c *Core) DismissOverlay(stream uint64) {
	h := c.plugins
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.overlay != 0 && h.overlay == stream {
		h.overlay = 0
		h.signal()
	}
}
