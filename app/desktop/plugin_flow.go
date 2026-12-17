package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

type liveStream struct {
	StreamInfo
	owner      *process
	input      string
	serial     uint64
	source     routing.Source
	lines      []captionLine
	finals     map[captionKey]bool
	recent     []captionKey
	closed     bool
	done       chan struct{}
	cause      error
	exposures  int // 请求将处理结果提供给本机的使用者数量
	processing map[processKey]*localProcess
	prior      *timing.Sample // 只属于这一条 open 的输入，不按来源文字跨实例复用
	producer   *localProcess  // 仅限本机处理派生的流，沿实际处理步骤计算此前耗时
}
type captionKey struct{ role, id string }
type captionLine struct {
	key captionKey
	ViewSample
}

type subscription struct {
	port             plugin.Port
	language, target string
	personal         bool
	revision, stream uint64
	rate             int
	required         *liveStream     // 进程只可引用自己 open 的输入
	localSource      *routing.Source // 仅本机协商要求的完整来源，进程无权接收结果
	result           *localResult
	problem          string
	negotiation      string
	pending          *pendingOutput
}

// 只有本机宿主能看到来源插件和最后一次准许的去向。
type StreamInfo struct {
	Provider   string `json:"provider,omitempty"`
	ID         uint64 `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Language   string `json:"language,omitempty"`
	Received   bool   `json:"received,omitempty"`
	Session    string `json:"session,omitempty"`
	Source     string `json:"source,omitempty"`
	Track      string `json:"track,omitempty"`
	Utterance  string `json:"utterance,omitempty"`
	Speaker    string `json:"speaker,omitempty"`
	Rate       int    `json:"rate,omitempty"`
	Microphone bool   `json:"microphone,omitempty"`
}
type RequestInfo struct {
	UsePersonalLanguage bool        `json:"usePersonalLanguage,omitempty"`
	Port                plugin.Port `json:"port"`
	Language            string      `json:"language,omitempty"`
	Target              string      `json:"target"`
	Revision            uint64      `json:"revision"`
	Stream              uint64      `json:"stream"`
	Input               uint64      `json:"input,omitempty"`
	Rate                int         `json:"rate,omitempty"`
	LocalOnly           bool        `json:"localOnly,omitempty"`
	Session             string      `json:"session,omitempty"`
	Source              string      `json:"source,omitempty"`
	Track               string      `json:"track,omitempty"`
	Speaker             string      `json:"speaker,omitempty"`
	Utterance           string      `json:"utterance,omitempty"`
	Pending             bool        `json:"pending,omitempty"`
	Reason              string      `json:"reason,omitempty"`
	Path                *OutputPath `json:"path,omitempty"`
	Problem             string      `json:"problem,omitempty"`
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
func portRate(p plugin.Port, rate int, opening bool) (int, error) {
	if rate == 0 {
		rate = p.Rate
	}
	if p.Rate != 0 && p.Rate != rate || (opening || rate != 0) && !plugin.ValidRate(p.Kind, rate) {
		return 0, errors.New("声音采样率无效或与端口声明不符")
	}
	return rate, nil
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

func messageSource(m plugin.Message) (routing.Source, bool) {
	s := routing.Source{Session: m.Session, Origin: m.Source, Track: m.Track, Speaker: m.Speaker, Utterance: m.Utterance}
	return s, plugin.Label(s.Session, 160) && plugin.Label(s.Origin, 160) && plugin.Label(s.Track, 160) &&
		plugin.Label(s.Speaker, 160) && plugin.Label(s.Utterance, 160)
}

func (h *pluginHost) receive(r *process, m plugin.Message) error {
	manifest := r.p.manifest
	if m.Elapsed != nil && (m.Op != "open" || !m.Elapsed.Valid()) {
		return errors.New("只能在打开来源时提供有效的输入耗时")
	}
	if m.UsePersonalLanguage && m.Op != "subscribe" {
		return errors.New("只有订阅能请求个人目标语种")
	}
	if m.LocalOnly && m.Op != "subscribe" {
		return errors.New("只能在订阅时指定结果仅留在本机")
	}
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
			return errors.New("视图未声明或缺少有效的视图数据")
		}
		v.value = m.Value
		v.revision++
	case "activate":
		return h.activateOutput(r, m)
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
			if m.UsePersonalLanguage {
				if lang != "" {
					return errors.New("不能同时指定固定语种和个人目标语种")
				}
				lang = h.personalLanguage
			}
			target := m.Target
			if target == "" {
				target = p.Name
			}
			if !plugin.Label(target, 2048) {
				return errors.New("接收目标无效")
			}
			rate, err := portRate(p, m.Rate, false)
			if err != nil {
				return err
			}
			if (m.LocalOnly || m.Negotiation != "") && !plugin.ID(m.Negotiation) {
				return errors.New("无效的协商标识")
			}
			sub := &subscription{port: p, personal: m.UsePersonalLanguage, language: lang, target: target, revision: h.number(), rate: rate, negotiation: m.Negotiation}
			if m.LocalOnly {
				src, valid := messageSource(m)
				if !valid || strings.TrimSpace(src.Session) == "" || strings.TrimSpace(src.Origin) == "" || strings.TrimSpace(src.Track) == "" {
					return errors.New("仅本机订阅需要有效的会话、来源和轨道")
				}
				sub.localSource = &src
			}
			if m.Stream != 0 {
				for _, src := range r.inputs {
					if src.serial == m.Stream {
						sub.required = src
						break
					}
				}
				if sub.required == nil {
					return errors.New("订阅指定的本次插件输入不存在")
				}
			}
			r.requests[p.ID] = sub
		}
	case "open":
		p, ok := portByID(manifest.Inputs, m)
		src, valid := messageSource(m)
		if !ok || len(r.inputs) >= 128 && r.inputs[m.ID] == nil || m.Stream <= r.lastStream || !valid {
			return errors.New("插件输入未声明或流编号已用过")
		}
		rate, err := portRate(p, m.Rate, true)
		if err != nil {
			return err
		}
		lang, err := portLanguage(p, m.Language)
		if err != nil {
			return err
		}
		if old := r.inputs[p.ID]; old != nil {
			h.closeStream(old)
		}
		r.lastStream = m.Stream
		meta := StreamInfo{Provider: manifest.ID, Name: manifest.Name + " · " + p.Name, Kind: p.Kind, Language: lang, Received: p.Received, Session: m.Session, Source: m.Source, Rate: rate}
		s := h.openStream(meta, src)
		if m.Elapsed != nil {
			s.prior = &timing.Sample{At: time.Now(), Elapsed: *m.Elapsed}
		}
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
	s := h.newStream(info, source)
	h.expose(s)
	return s
}

// 程序抓音和中间结果也有独立来源编号，只有显式开放的流可以被选作去向的输入。
func (h *pluginHost) newStream(info StreamInfo, source routing.Source) *liveStream {
	info.ID = h.number()
	info.Track, info.Speaker, info.Utterance = source.Track, source.Speaker, source.Utterance
	if source.Session == "" {
		source.Session = fmt.Sprint("vox-", info.ID)
	}
	if source.Origin == "" {
		source.Origin = localNode
	}
	if source.Track == "" {
		source.Track = strconv.FormatUint(info.ID, 10)
	}
	return &liveStream{StreamInfo: info, source: source, done: make(chan struct{}),
		processing: map[processKey]*localProcess{}, finals: map[captionKey]bool{}}
}
func (h *pluginHost) expose(s *liveStream) {
	if !s.closed && h.streams[s.ID] == nil {
		h.streams[s.ID] = s
		h.signal()
	}
}
func (h *pluginHost) closeStream(s *liveStream) {
	h.endStream(s, errors.New("输入已经停止"))
}

func (h *pluginHost) endStream(s *liveStream, cause error) {
	if s.closed {
		return
	}
	s.closed = true
	s.cause = cause
	close(s.done)
	for _, p := range s.processing {
		h.endProcess(p, cause)
	}
	if s.owner != nil {
		delete(s.owner.inputs, s.input)
	}
	h.conceal(s)
}

// 同一份结果也可能仍被后续步骤使用。撤回直接访问时一起撤销旧绑定。
func (h *pluginHost) conceal(s *liveStream) {
	if h.streams[s.ID] != s {
		return
	}
	delete(h.streams, s.ID)
	for _, p := range h.plugins {
		if r := p.run; r != nil {
			for _, v := range r.views {
				if _, exists := v.sources[s.ID]; exists {
					delete(v.sources, s.ID)
					v.revision++
				}
			}
			for key, sub := range r.requests {
				if sub.required == s {
					h.unbind(r, sub)
					delete(r.requests, key)
				} else if sub.stream == s.ID || sub.result != nil && sub.result.input == s || sub.pending != nil && sub.pending.plan.input == s {
					if s.cause != nil && sub.result != nil && len(sub.result.steps) != 0 {
						sub.problem = "来源或处理已结束，请重新选择"
					}
					h.unbind(r, sub)
				}
			}
		}
	}
	h.signal()
}

// 实时帧和缓存字幕入队、写入插件前都要核对。仅本机协商不授予正文读取权。
func (h *pluginHost) canDeliver(sub *subscription, epoch uint64) bool {
	return sub.localSource == nil && (sub.port.Scope == plugin.Local || !h.paused && h.epoch == epoch)
}

func (h *pluginHost) deliver(r *process, sub *subscription, s *liveStream, b json.RawMessage) {
	if !h.canDeliver(sub, h.epoch) {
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
	if s.closed || h.closed {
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
	for _, p := range s.processing {
		select {
		case p.frames <- f:
			p.timing.begin()
		default:
			h.endProcess(p, errors.New("本机处理跟不上输入，已停止"))
		}
	}
	if h.streams[s.ID] != s {
		return
	}
	// 同一帧只编码一次，只有用户选择的视图或进程能收到。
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
				if sub.stream == s.ID && sub.localSource == nil && data() {
					h.deliver(r, sub, s, sample.Value)
				}
			}
		}
	}
}
