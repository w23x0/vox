package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

type liveStream struct {
	StreamInfo
	owner   *process
	input   string
	serial  uint64
	source  routing.Source
	lines   []captionLine
	finals  map[captionKey]bool
	recent  []captionKey
	readers map[*streamTap]bool
}
type captionKey struct{ role, id string }
type captionLine struct {
	key captionKey
	ViewSample
}

// 供桌面音频处理读取。取消订阅、换流和关闭有同一把锁保护。
type streamTap struct {
	data chan contract.Frame
	stop context.CancelCauseFunc
}
type subscription struct {
	port             plugin.Port
	language, target string
	revision, stream uint64
}

// 只有本机界面能看到来源插件和最后一次准许的去向。
type StreamInfo struct {
	Provider string `json:"provider,omitempty"`
	ID       uint64 `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Language string `json:"language,omitempty"`
	Received bool   `json:"received,omitempty"`
	Session  string `json:"session,omitempty"`
	Source   string `json:"source,omitempty"`
	Track    string `json:"track,omitempty"`
	Speaker  string `json:"speaker,omitempty"`
	Rate     int    `json:"rate,omitempty"`
}
type RequestInfo struct {
	Port     plugin.Port `json:"port"`
	Language string      `json:"language,omitempty"`
	Target   string      `json:"target"`
	Revision uint64      `json:"revision"`
	Stream   uint64      `json:"stream"`
}

func (h *pluginHost) number() uint64 { h.next++; return h.next }
func portByID(ports []plugin.Port, m plugin.Message) (plugin.Port, bool) {
	if !plugin.ID(m.ID) {
		return plugin.Port{}, false
	}
	id := m.Port
	if id == "" {
		id = m.ID
	}
	for _, p := range ports {
		if p.ID == id {
			p.ID = m.ID
			return p, true
		}
	}
	return plugin.Port{}, false
}
func portLanguage(p plugin.Port, v string) (string, error) {
	if v == "" {
		v = p.Language
	}
	if !plugin.Language(v) || p.Language != "" && p.Language != v {
		return "", errors.New("插件请求了未声明的语言")
	}
	return v, nil
}

func (h *pluginHost) receive(r *process, m plugin.Message) error {
	manifest := r.p.manifest
	if m.Op == "ready" && !r.ready {
		r.ready = true
		h.signal()
		return nil
	}
	if !r.ready {
		return errors.New("插件未完成启动握手")
	}
	switch m.Op {
	case "status":
		if !plugin.Label(m.Status, 512) {
			return errors.New("无效的插件状态")
		}
		r.status = m.Status
	case "view":
		v := r.views[m.ID]
		if v == nil || len(m.Value) == 0 || len(m.Value) > plugin.MaxLine-256 {
			return errors.New("页面未声明或缺少有效的页面数据")
		}
		v.value = m.Value
		v.revision++
	case "subscribe", "unsubscribe":
		p, ok := portByID(manifest.Outputs, m)
		if !ok || len(r.requests) >= 128 && r.requests[m.ID] == nil {
			return errors.New("插件使用了未声明的输出或订阅过多")
		}
		if old := r.requests[m.ID]; old != nil {
			h.unbind(r, old)
			delete(r.requests, m.ID)
		}
		if m.Op == "subscribe" {
			lang, err := portLanguage(p, m.Language)
			if err != nil {
				return err
			}
			target := m.Target
			if target == "" {
				target = p.Name
			}
			if !plugin.Label(target, 2048) {
				return errors.New("接收目标无效")
			}
			r.requests[p.ID] = &subscription{port: p, language: lang, target: target, revision: h.number()}
		}
	case "open":
		p, ok := portByID(manifest.Inputs, m)
		if !ok || len(r.inputs) >= 128 && r.inputs[m.ID] == nil || m.Stream <= r.lastStream || !plugin.Label(m.Session, 160) || !plugin.Label(m.Source, 160) || !plugin.Label(m.Track, 160) || !plugin.Label(m.Speaker, 160) {
			return errors.New("插件输入未声明或流编号已用过")
		}
		if p.Kind == "voice" && (m.Rate < 8000 || m.Rate > 192000) || p.Kind != "voice" && m.Rate != 0 {
			return errors.New("无效的音频采样率")
		}
		lang, err := portLanguage(p, m.Language)
		if err != nil {
			return err
		}
		if old := r.inputs[p.ID]; old != nil {
			h.closeStream(old)
		}
		r.lastStream = m.Stream
		meta := StreamInfo{Provider: manifest.ID, Name: manifest.Name + " · " + p.Name, Kind: p.Kind, Language: lang, Received: p.Received, Session: m.Session, Source: m.Source, Rate: m.Rate}
		s := h.openStream(meta, routing.Source{Session: m.Session, Origin: m.Source, Track: m.Track, Speaker: m.Speaker})
		s.owner, s.input, s.serial = r, p.ID, m.Stream
		r.inputs[p.ID] = s
	case "data", "close":
		s := r.inputs[m.ID]
		// 迟到的数据不属于新流，也不应影响这个进程同时接收的其他流。
		if s == nil || s.serial != m.Stream {
			return nil
		}
		if m.Op == "close" {
			h.closeStream(s)
			return nil
		}
		f, err := plugin.Frame(s.Kind, m.Value)
		if err != nil {
			return err
		}
		h.publish(s, f)
		return nil
	default:
		return errors.New("未知的插件操作")
	}
	h.signal()
	return nil
}

func (h *pluginHost) openStream(info StreamInfo, source routing.Source) *liveStream {
	info.ID = h.number()
	info.Track, info.Speaker = source.Track, source.Speaker
	if source.Session == "" {
		source.Session = fmt.Sprint("vox-", info.ID)
	}
	if source.Origin == "" {
		source.Origin = "desktop"
	}
	if source.Track == "" {
		source.Track = strconv.FormatUint(info.ID, 10)
	}
	s := &liveStream{StreamInfo: info, source: source, readers: map[*streamTap]bool{}, finals: map[captionKey]bool{}}
	h.streams[s.ID] = s
	h.signal()
	return s
}
func (h *pluginHost) closeStream(s *liveStream) {
	if h.streams[s.ID] != s {
		return
	}
	delete(h.streams, s.ID)
	if s.owner != nil {
		delete(s.owner.inputs, s.input)
	}
	for _, p := range h.plugins {
		if r := p.run; r != nil {
			for _, v := range r.views {
				if _, exists := v.sources[s.ID]; exists {
					delete(v.sources, s.ID)
					v.revision++
				}
			}
			for _, sub := range r.requests {
				if sub.stream == s.ID {
					h.unbind(r, sub)
				}
			}
		}
	}
	for reader := range s.readers {
		reader.stop(errors.New("插件声音已结束"))
		close(reader.data)
		delete(s.readers, reader)
	}
	h.signal()
}

func (h *pluginHost) unbind(r *process, sub *subscription) {
	if sub.stream != 0 {
		h.queue(r, delivery{msg: plugin.Message{Op: "end", ID: sub.port.ID, Stream: sub.stream}})
		sub.stream = 0
		sub.revision = h.number()
	}
}

// 用户批准的是当前这条需求、当前这一路输入。插件随后改变目标时不能沿用。
func (h *pluginHost) bind(id, port string, revision, stream uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.plugins[id]
	if p == nil || p.run == nil {
		return errors.New("插件已停止")
	}
	r := p.run
	sub := r.requests[port]
	if sub == nil || sub.revision != revision {
		return errors.New("接收目标已改变，请重新选择")
	}
	if sub.stream == stream {
		return nil
	}
	if stream == 0 {
		h.unbind(r, sub)
		h.signal()
		return nil
	}
	s := h.streams[stream]
	if s == nil {
		return errors.New("这一路内容已结束")
	}
	input := routing.Info{Kind: plugin.Kind(s.Kind), Language: s.Language}
	want := routing.Info{Kind: plugin.Kind(sub.port.Kind), Language: sub.language}
	if want.Language == "" {
		want.Language = input.Language
	}
	// 此处只接已存在的结果。请求另一种结果需单独开启处理，不因多一处显示而重调模型。
	in := routing.Input{ID: strconv.FormatUint(s.ID, 10), At: "desktop", Source: s.source, Info: input}
	net := routing.Network{Inputs: []routing.Input{in}, Channels: []routing.Hop{{ID: port, From: "desktop", To: "destination", Supports: want.Kind, Only: want, Allowed: want.Kind}}}
	if _, err := net.Plan(routing.Demand{Source: s.source, Receiver: "destination", Want: want}, nil); err != nil {
		return errors.New("内容类型或语种与接收方的需求不符")
	}
	h.unbind(r, sub)
	sub.stream = stream
	sub.revision = h.number()
	// 只有本机显示需要衔接正在看的字幕。新接入的外发目标绝不回放。
	if sub.port.Scope == plugin.Local {
		for _, line := range s.lines {
			h.deliver(r, sub, s, line.Value)
		}
	}
	h.signal()
	return nil
}

func (h *pluginHost) deliver(r *process, sub *subscription, s *liveStream, b json.RawMessage) {
	if h.paused && sub.port.Scope != plugin.Local {
		return
	}
	h.queue(r, delivery{msg: plugin.Message{Op: "deliver", ID: sub.port.ID, Stream: s.ID, Language: s.Language, Rate: s.Rate, Value: b}, sub: sub, stream: s.ID, epoch: h.epoch, revision: sub.revision})
}

// 同一来源、同一角色、同一句话的预览只更新原行。离开该流后释放全部缓存。
func (s *liveStream) update(c contract.Caption, sample ViewSample) bool {
	key := captionKey{c.Role, c.ID}
	if s.finals[key] {
		return false
	}
	if c.Final {
		if len(s.recent) >= 512 {
			delete(s.finals, s.recent[0])
			s.recent = s.recent[1:]
		}
		s.recent = append(s.recent, key)
		s.finals[key] = true
	}
	for i, line := range s.lines {
		if line.key == key {
			s.lines[i].Value = sample.Value
			return true
		}
	}
	s.lines = append(s.lines, captionLine{key, sample})
	if len(s.lines) > 6 {
		s.lines = s.lines[1:]
	}
	return true
}

func (h *pluginHost) publish(s *liveStream, f contract.Frame) {
	if h.streams[s.ID] != s {
		return
	}
	var sample ViewSample
	if s.Kind == "captions" {
		var c contract.Caption
		if plugin.Decode(f.Data, &c) != nil {
			return
		}
		sample = ViewSample{h.number(), f.Data}
		if !s.update(c, sample) {
			return
		}
	}
	for tap := range s.readers {
		select {
		case tap.data <- f:
		default:
			tap.stop(errors.New("插件声音处理跟不上，翻译已停止"))
			delete(s.readers, tap)
			close(tap.data)
		}
	}
	// 同一帧只编码一次，只有用户选择的页面或进程能收到。
	data := func() bool {
		if sample.Value == nil {
			b, err := plugin.Value(f)
			if err != nil {
				return false
			}
			sample = ViewSample{h.number(), b}
		}
		return true
	}
	for _, p := range h.plugins {
		if r := p.run; r != nil {
			for _, v := range r.views {
				if _, ok := v.sources[s.ID]; ok && data() {
					if s.Kind != "captions" {
						v.sources[s.ID] = sample
					}
					v.revision++
					h.signal()
				}
			}
			for _, sub := range r.requests {
				if sub.stream == s.ID && data() {
					h.deliver(r, sub, s, sample.Value)
				}
			}
		}
	}
}
