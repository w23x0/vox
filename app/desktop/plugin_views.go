package desktop

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/w23x0/Vox/app/plugin"
)

// 页面引用只由可信的外壳构造。停用、重启或重装后，旧页面的引用立即失效。
type ViewRef struct {
	ID       string `json:"id"`
	Instance uint64 `json:"instance"`
	View     string `json:"view"`
}

// Workspace 只携带页面的管理信息。资源和内容按页面读取，不广播给其他页面。
type ViewInfo struct {
	ViewRef
	Revision uint64          `json:"revision"`
	Window   uint64          `json:"window"`
	Streams  []uint64        `json:"streams"`
	Layer    *LayerPlacement `json:"layer,omitempty"`
	Problem  string          `json:"problem,omitempty"`
}

type ViewBundle struct {
	HTML        string `json:"html"`
	CSS         string `json:"css,omitempty"`
	Script      string `json:"script,omitempty"`
	Interactive bool   `json:"interactive"`
}

type viewRun struct {
	ref    ViewRef
	spec   plugin.View
	bundle ViewBundle
	value  json.RawMessage
	// 只有明确选中的流才有条目。关闭流即撤销授权，重开的同名流有新编号。
	sources          map[uint64]ViewSample
	revision, window uint64
	layer            *layerProcess
	problem          string
}

// 页面是当前画面的快照。需要逐帧处理音频或接收完整事件序列时使用进程端口。
type ViewData struct {
	Revision uint64            `json:"revision"`
	Value    json.RawMessage   `json:"value"`
	Settings map[string]string `json:"settings"`
	Streams  []ViewStream      `json:"streams"`
}
type ViewStream struct {
	ID       uint64       `json:"id"`
	Kind     string       `json:"kind"`
	Language string       `json:"language,omitempty"`
	Rate     int          `json:"rate,omitempty"`
	Received bool         `json:"received,omitempty"`
	Session  string       `json:"session,omitempty"`
	Source   string       `json:"source,omitempty"`
	Track    string       `json:"track,omitempty"`
	Speaker  string       `json:"speaker,omitempty"`
	Samples  []ViewSample `json:"samples"`
}
type ViewSample struct {
	Order uint64          `json:"order"`
	Value json.RawMessage `json:"value"`
}

func (r *process) initViews(assets map[string]string) {
	r.views = map[string]*viewRun{}
	for _, v := range r.p.manifest.Views {
		r.views[v.ID] = &viewRun{
			ref:     ViewRef{r.p.manifest.ID, r.instance, v.ID},
			spec:    v,
			bundle:  ViewBundle{assets[v.HTML], assets[v.CSS], assets[v.Script], r.p.manifest.Entry != ""},
			sources: map[uint64]ViewSample{}, revision: 1,
		}
	}
}

func (v *viewRun) info() ViewInfo {
	info := ViewInfo{ViewRef: v.ref, Revision: v.revision, Window: v.window, Streams: sortedKeys(v.sources), Problem: v.problem}
	if v.layer != nil {
		place := v.layer.place
		info.Layer = &place
	}
	if info.Streams == nil {
		info.Streams = []uint64{}
	}
	return info
}

func (h *pluginHost) findView(ref ViewRef) (*process, *viewRun, error) {
	p := h.plugins[ref.ID]
	if p != nil && p.run != nil && p.run.ready && p.run.instance == ref.Instance && p.run.ctx.Err() == nil {
		if v := p.run.views[ref.View]; v != nil {
			return p.run, v, nil
		}
	}
	return nil, nil, errors.New("插件页面已关闭或已重新启动")
}

func (h *pluginHost) viewDataLocked(r *process, v *viewRun) ViewData {
	out := ViewData{Revision: v.revision, Value: v.value, Settings: maps.Clone(r.p.config.Values), Streams: []ViewStream{}}
	for _, id := range sortedKeys(v.sources) {
		s := h.streams[id]
		if s == nil {
			continue
		}
		part := ViewStream{ID: id, Kind: s.Kind, Language: s.Language, Rate: s.Rate, Received: s.Received,
			Session: s.Session, Source: s.Source, Track: s.Track, Speaker: s.Speaker, Samples: []ViewSample{}}
		if s.Kind == "captions" {
			for _, line := range s.lines {
				part.Samples = append(part.Samples, line.ViewSample)
			}
		} else if frame := v.sources[id]; frame.Order != 0 {
			part.Samples = append(part.Samples, frame)
		}
		out.Streams = append(out.Streams, part)
	}
	return out
}
func (h *pluginHost) viewData(ref ViewRef) (ViewData, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, v, err := h.findView(ref)
	if err != nil {
		return ViewData{}, err
	}
	return h.viewDataLocked(r, v), nil
}
func (h *pluginHost) viewBundle(ref ViewRef) (ViewBundle, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, v, err := h.findView(ref)
	if err != nil {
		return ViewBundle{}, err
	}
	return v.bundle, nil
}
func (h *pluginHost) viewEvent(ref ViewRef, value json.RawMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, v, err := h.findView(ref)
	if err != nil {
		return err
	}
	if r.out == nil || len(value) > 64<<10 || !json.Valid(value) {
		return errors.New("页面没有对应进程或操作内容无效")
	}
	h.queue(r, delivery{msg: plugin.Message{Op: "event", ID: v.spec.ID, Value: value}})
	return nil
}

func (h *pluginHost) viewSource(ref ViewRef, stream uint64, on bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, v, err := h.findView(ref)
	if err != nil {
		return err
	}
	s := h.streams[stream]
	if s == nil || !slices.Contains(v.spec.Accepts, s.Kind) {
		return errors.New("来源已结束或页面不接收这种内容")
	}
	if _, exists := v.sources[stream]; exists == on {
		return nil
	}
	if on {
		if len(v.sources) >= 32 {
			return errors.New("单个页面最多同时接入 32 路内容")
		}
		v.sources[stream] = ViewSample{}
	} else {
		delete(v.sources, stream)
	}
	v.revision++
	h.signal()
	return nil
}

// 关闭事件只作用于打开时的窗口，迟到的事件不会关掉重新打开的窗口。
func (h *pluginHost) viewWindow(ref ViewRef, open bool, window uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, v, err := h.findView(ref)
	if err != nil {
		return err
	}
	if open && v.window == 0 {
		v.window = h.number()
		h.signal()
	}
	if !open && v.window != 0 && v.window == window {
		v.window = 0
		h.signal()
	}
	return nil
}

func (h *pluginHost) viewCall(method string, params json.RawMessage) (any, error) {
	var err error
	switch method {
	case "viewBundle", "viewData":
		var ref ViewRef
		if err = decode(params, &ref); err != nil {
			return nil, err
		}
		if method == "viewBundle" {
			return h.viewBundle(ref)
		}
		return h.viewData(ref)
	case "viewEvent":
		var p struct {
			ViewRef
			Value json.RawMessage
		}
		if err = decode(params, &p); err == nil {
			err = h.viewEvent(p.ViewRef, p.Value)
		}
		return nil, err
	case "viewSource":
		var p struct {
			ViewRef
			Stream  uint64
			Enabled *bool
		}
		if err = decode(params, &p); err == nil {
			if p.Enabled == nil {
				return nil, errors.New("缺少显示状态")
			}
			err = h.viewSource(p.ViewRef, p.Stream, *p.Enabled)
		}
	case "viewWindow":
		var p struct {
			ViewRef
			Open   *bool
			Window uint64
		}
		if err = decode(params, &p); err == nil {
			if p.Open == nil {
				return nil, errors.New("缺少窗口状态")
			}
			err = h.viewWindow(p.ViewRef, *p.Open, p.Window)
		}
	case "viewLayer":
		var p struct {
			ViewRef
			Place *LayerPlacement
		}
		if err = decode(params, &p); err == nil {
			err = h.viewLayer(p.ViewRef, p.Place)
		}
	case "hideLayers":
		if err = decode(params, &struct{}{}); err == nil {
			h.hideLayers()
		}
	}
	if err != nil {
		return nil, err
	}
	return h.snapshot(), nil
}
