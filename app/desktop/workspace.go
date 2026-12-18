package desktop

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/w23x0/Vox/app/plugin"
)

type Workspace struct {
	PersonalLanguage string          `json:"personalLanguage,omitempty"`
	Revision         uint64          `json:"revision"`
	Paused           bool            `json:"paused"`
	Problem          string          `json:"problem,omitempty"`
	Plugins          []PluginState   `json:"plugins"`
	Streams          []StreamInfo    `json:"streams"`
	Processors       []ProcessorInfo `json:"processors,omitempty"`
}
type PluginState struct {
	Manifest            plugin.Manifest   `json:"manifest"`
	Enabled             bool              `json:"enabled"`
	Running             bool              `json:"running"`
	Ready               bool              `json:"ready"`
	Problem             string            `json:"problem,omitempty"`
	Status              string            `json:"status,omitempty"`
	Settings            map[string]string `json:"settings"`
	GrantedCapabilities []string          `json:"grantedCapabilities"`
	Source              *pluginSource     `json:"source,omitempty"`
	Views               []ViewInfo        `json:"views"`
	Requests            []RequestInfo     `json:"requests"`
}

// 宿主可直接使用 Go 返回值。复制各声明，避免调用方修改插件的收发权限。
func manifestSnapshot(m plugin.Manifest) plugin.Manifest {
	m.Inputs = slices.Clone(m.Inputs)
	m.Outputs = slices.Clone(m.Outputs)
	m.Settings = slices.Clone(m.Settings)
	m.Views = slices.Clone(m.Views)
	m.Capabilities = slices.Clone(m.Capabilities)
	for i := range m.Views {
		m.Views[i].Accepts = slices.Clone(m.Views[i].Accepts)
	}
	return m
}

func (h *pluginHost) snapshot() Workspace {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := Workspace{PersonalLanguage: h.personalLanguage, Revision: h.revision, Paused: h.paused, Problem: h.problem, Plugins: []PluginState{}, Streams: []StreamInfo{}, Processors: slices.Clone(h.processors)}
	for _, id := range sortedKeys(h.plugins) {
		p := h.plugins[id]
		granted := append([]string{}, p.config.Capabilities...)
		if granted == nil {
			granted = []string{}
		}
		var src *pluginSource
		if p.config.Source != nil {
			cp := *p.config.Source
			src = &cp
		}
		st := PluginState{Manifest: manifestSnapshot(p.manifest), Enabled: p.config.Enabled, Problem: p.problem,
			Settings: maps.Clone(p.config.Values), GrantedCapabilities: granted, Source: src, Views: []ViewInfo{}, Requests: []RequestInfo{}}
		if r := p.run; r != nil {
			st.Ready, st.Running, st.Status = r.ready, true, r.status
			if r.ready {
				for _, v := range p.manifest.Views {
					st.Views = append(st.Views, r.views[v.ID].info())
				}
			}
			for _, key := range sortedKeys(r.requests) {
				sub := r.requests[key]
				st.Requests = append(st.Requests, sub.info())
			}
		}
		w.Plugins = append(w.Plugins, st)
	}
	for _, key := range sortedKeys(h.streams) {
		w.Streams = append(w.Streams, h.streams[key].StreamInfo)
	}
	return w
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
	case "setPluginCapabilities":
		var p struct {
			ID           string
			Capabilities *[]string
		}
		if err = decode(params, &p); err == nil {
			if p.Capabilities == nil {
				return nil, errors.New("缺少能力列表")
			}
			err = h.setCapabilities(p.ID, *p.Capabilities)
		}
	case "pluginReleases":
		var p struct{ Repo string }
		if err = decode(params, &p); err == nil {
			releases, rerr := h.releases(p.Repo)
			if rerr != nil {
				return nil, rerr
			}
			return releases, nil
		}
	case "installPluginRelease":
		var p struct {
			Repo string
			Tag  string
		}
		if err = decode(params, &p); err == nil {
			_, err = h.installRelease(p.Repo, p.Tag)
		}
	case "removePlugin":
		var p struct{ ID string }
		if err = decode(params, &p); err == nil {
			err = h.configure(p.ID, nil, nil, true)
		}
	case "planOutput", "bindOutput":
		var b outputBinding
		if err = decode(params, &b); err == nil {
			if method == "planOutput" {
				return c.planOutput(b)
			}
			err = c.bindOutput(b)
		}
	case "setPersonalLanguage":
		var p struct{ Language *string }
		if err = decode(params, &p); err == nil {
			if p.Language == nil {
				return nil, errors.New("请指定个人目标语种，清空时传空字符串")
			}
			err = h.setPersonalLanguage(*p.Language)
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
	}
	if err != nil {
		return nil, err
	}
	return h.snapshot(), nil
}
