package desktop

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/w23x0/Vox/app/plugin"
)

// ViewRef 绑定本次启用的插件实例。停用、重启或重装后，旧引用立即失效。
type ViewRef struct {
	ID       string `json:"id"`
	Instance uint64 `json:"instance"`
	View     string `json:"view"`
}

// Workspace 只广播元数据。内容按视图读取，避免把私有内容混入状态通知。
type ViewInfo struct {
	ViewRef
	Revision uint64   `json:"revision"`
	Streams  []uint64 `json:"streams"`
}

type viewRun struct {
	ref   ViewRef
	spec  plugin.View
	page  ViewBundle
	value json.RawMessage
	// 只有明确选中的流才有条目。关闭流即撤销授权，重开的同名流有新编号。
	sources  map[uint64]ViewSample
	revision uint64
}

// ViewBundle 是一页的全部文件内容。Interactive 表示页面能否把操作发回提供它的一方。
type ViewBundle struct {
	HTML        string `json:"html"`
	CSS         string `json:"css,omitempty"`
	Script      string `json:"script,omitempty"`
	Interactive bool   `json:"interactive"`
}

// ViewData 是一次快照。需要逐帧处理或接收完整事件序列时使用进程端口。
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
			page:    ViewBundle{assets[v.HTML], assets[v.CSS], assets[v.Script], r.p.manifest.Entry != ""},
			sources: map[uint64]ViewSample{}, revision: 1,
		}
	}
}

func (v *viewRun) info() ViewInfo {
	info := ViewInfo{ViewRef: v.ref, Revision: v.revision, Streams: sortedKeys(v.sources)}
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
	return nil, nil, errors.New("插件视图已关闭或已重新启动")
}

// view 是这一路的说明和最近几条字幕。其他类型不缓存正文。
func (s *liveStream) view() ViewStream {
	v := ViewStream{ID: s.ID, Kind: s.Kind, Language: s.Language, Rate: s.Rate, Received: s.Received,
		Session: s.Session, Source: s.Source, Track: s.Track, Speaker: s.Speaker, Samples: []ViewSample{}}
	for _, line := range s.lines {
		v.Samples = append(v.Samples, ViewSample{line.Order, slices.Clone(line.Value)})
	}
	return v
}

// routeData 给出正在交给插件某项需求的内容，让没有页面的插件也能看清它收到了什么。还没有内容时为空。
func (h *pluginHost) routeData(id, port string) (*ViewStream, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.plugins[id]
	if p == nil || p.run == nil || p.run.requests[port] == nil {
		return nil, errors.New("插件没有在要这份内容")
	}
	s := h.streams[p.run.requests[port].stream]
	if s == nil {
		return nil, nil
	}
	v := s.view()
	return &v, nil
}

func (h *pluginHost) viewDataLocked(r *process, v *viewRun) ViewData {
	out := ViewData{Revision: v.revision, Value: slices.Clone(v.value), Settings: maps.Clone(r.p.config.Values), Streams: []ViewStream{}}
	for _, id := range sortedKeys(v.sources) {
		s := h.streams[id]
		if s == nil {
			continue
		}
		part := s.view()
		if frame := v.sources[id]; frame.Order != 0 {
			part.Samples = append(part.Samples, ViewSample{frame.Order, slices.Clone(frame.Value)})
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
	r, v, err := h.findView(ref)
	if err != nil {
		return ViewBundle{}, err
	}
	if r.p.run != r {
		return ViewBundle{}, errors.New("插件视图已关闭或已重新启动")
	}
	if v.spec.HTML == "" {
		return ViewBundle{}, errors.New("这个视图只提供数据，没有自带页面")
	}
	return v.page, nil
}
func (h *pluginHost) viewEvent(ref ViewRef, value json.RawMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, v, err := h.findView(ref)
	if err != nil {
		return err
	}
	if r.out == nil || len(value) > 64<<10 || !json.Valid(value) {
		return errors.New("视图没有对应进程或事件无效")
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
		return errors.New("来源已结束或视图不接收这种内容")
	}
	if _, exists := v.sources[stream]; exists == on {
		return nil
	}
	if on {
		if len(v.sources) >= 32 {
			return errors.New("单个视图最多同时接入 32 路内容")
		}
		v.sources[stream] = ViewSample{}
	} else {
		delete(v.sources, stream)
	}
	v.revision++
	h.signal()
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
				return nil, errors.New("缺少来源授权状态")
			}
			err = h.viewSource(p.ViewRef, p.Stream, *p.Enabled)
		}
	}
	if err != nil {
		return nil, err
	}
	return h.snapshot(), nil
}
