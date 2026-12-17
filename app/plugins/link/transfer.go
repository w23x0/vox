package main

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
)

type binding struct {
	port     string
	serial   uint64 // 接收时为本进程的流号，发送时为宿主本次交付的流号
	approval plugin.Candidates
	revision uint64
	active   bool
}

type transfer struct {
	ep          *flowgw.Endpoint
	negotiation string // 同一份上行重新选择受众时，核对来源和处理别名
	choice      string
	binding
	retained *binding // 旧订阅只维持原批准的处理，不向新接收者交付其帧
	p        flowgw.Permit
	data     node.DialOptions
	link     *flowgw.Link
	model    *captiongw.TranslationLink
	rate     int
}

// 发布和接收端的本机候选均由宿主订阅管理。只有获选的网络下行提供输入流。
func (t *transfer) subscription() bool { return t.ep.Sending() || t.link == nil }

type incoming struct {
	t     *transfer
	frame contract.Frame
	err   error
}

func (x *connection) nextPort() string {
	*x.serial++
	return "flow-" + strconv.FormatUint(*x.serial, 10)
}

func (x *connection) open(t *transfer, elapsed routing.Timing) {
	t.port = x.nextPort()
	t.serial = *x.serial
	p := t.p
	src := p.Topic.Source
	open := plugin.Message{Op: "open", ID: t.port, Port: plugin.KindName(p.Topic.Info.Kind), Stream: t.serial, Language: p.Topic.Info.Language, Session: src.Session, Track: src.Track, Source: src.Origin, Speaker: src.Speaker, Utterance: src.Utterance}
	if elapsed != (routing.Timing{}) {
		open.Elapsed = &elapsed
	}
	if p.Topic.Info.Kind == routing.Voice {
		open.Rate = x.rate
	}
	x.emit(open)
	go x.read(t)
}

func (x *connection) receivers(t *transfer, readyOnly bool) []string {
	peers := []string{}
	for _, r := range x.requests {
		if r.ep == t.ep && r.receiver != "" && (r.ready || !readyOnly) {
			peers = append(peers, r.receiver)
		}
	}
	slices.Sort(peers)
	return peers
}

// 每次增加接收者都使用新的订阅 ID。旧绑定排队中的 deliver、end 不属于新实例。
func (x *connection) bind(t *transfer) {
	p := t.p
	if t.active && len(t.approval.Options) != 0 {
		// 新订阅确认并接手引用后再释放，避免模型被关掉又重开。
		prior := t.binding
		t.retained = &prior
	} else if t.port != "" {
		x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: plugin.KindName(p.Input().Kind)})
	}
	t.binding = binding{port: x.nextPort()}
	target := strings.Join(x.receivers(t, false), "、")
	if p.Process != nil {
		target = "原声交给 " + p.Process.Model + " 代译（服务方额度），" + p.Topic.Info.Language + " 译文给 " + target
	}
	request := plugin.Message{Op: "subscribe", ID: t.port, Negotiation: t.negotiation, Port: plugin.KindName(p.Input().Kind), Language: p.Input().Language, Target: target}
	if !t.ep.Sending() {
		src := p.Topic.Source
		request.LocalOnly = true
		request.Session, request.Source, request.Track = src.Session, src.Origin, src.Track
		request.Speaker, request.Utterance = src.Speaker, src.Utterance
		request.Target = "仅本机使用，与同源网络下行比较"
	}
	// 原声转发的采样率在连接设置中已知，绑定时就能排除格式不符的输入。
	// 代译模型的实际采样率要等服务确认，继续在发送前核对。
	if p.Process == nil && p.Input().Kind == routing.Voice {
		request.Rate = x.rate
	}
	x.emit(request)
}

// 无论上行用于转发还是加工，都等真正收到第一帧才连接。
func (x *connection) upload(t *transfer) error {
	c, err := dial(x.ctx, x.address)
	if err != nil {
		return err
	}
	if t.p.Process != nil {
		t.model, err = captiongw.OpenFlowTranslation(x.ctx, c, t.data, captiongw.FlowOptions{Expected: t.p, AllowVoice: true})
		if err != nil {
			return err
		}
		t.rate = t.model.AudioIn().Rate
	} else {
		t.link, err = flowgw.Open(x.ctx, c, t.data)
		if err != nil {
			return err
		}
		if t.p.Input().Kind == routing.Voice {
			t.rate = x.rate
		}
	}
	go x.read(t)
	return nil
}

func (x *connection) read(t *transfer) {
	for {
		item := incoming{t: t}
		if t.model != nil {
			_, item.err = t.model.Wait(x.ctx)
			if item.err == nil {
				item.err = io.EOF
			}
		} else {
			item.frame, item.err = t.link.Recv(x.ctx)
		}
		select {
		case x.events <- item:
		case <-x.ctx.Done():
			return
		}
		if item.err != nil {
			return
		}
	}
}

func (x *connection) send(t *transfer, m plugin.Message) error {
	// 取消与数据走不同连接。服务端确认移除这一成员之前，不再交付或缓存新帧。
	for _, r := range x.requests {
		if r.ep == t.ep && r.stopping {
			return nil
		}
	}
	if m.Stream == 0 || t.p.Input().Language != "" && m.Language != t.p.Input().Language {
		return node.ErrBadRequest
	}
	f, err := plugin.Frame(plugin.KindName(t.p.Input().Kind), m.Value)
	if err != nil {
		return err
	}
	if f.Codec == contract.CodecCaption {
		var c contract.Caption
		if plugin.Decode(f.Data, &c) != nil || c.Role != contract.CaptionTarget {
			return nil
		}
	}
	if t.link == nil && t.model == nil {
		if err := x.upload(t); err != nil {
			return err
		}
	}
	if m.Rate != t.rate {
		return node.ErrBadRequest
	}
	if t.serial == 0 {
		t.serial = m.Stream
	}
	w, cancel := context.WithTimeout(x.ctx, 2*time.Second)
	defer cancel()
	if t.model != nil {
		return t.model.Send(w, f.Data)
	}
	return t.link.Send(w, f)
}

// 新成员退出或改为本机处理，且只剩原订阅实际交付过的需求时，继续原处理。
// 即使同一设备退出再加入，也属于新的需求，不能继承之前的授权。
func (x *connection) refreshBinding(t *transfer) {
	if t.retained != nil {
		original := true
		for _, r := range x.requests {
			if r.ep == t.ep && !r.attached {
				original = false
				break
			}
		}
		if original {
			x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: plugin.KindName(t.p.Input().Kind)})
			t.binding, t.retained = *t.retained, nil
			return
		}
	}
	if t.revision == 0 {
		x.bind(t)
	} else {
		x.activate(t)
	}
}

func (x *connection) releaseRetained(t *transfer) {
	if t.retained != nil {
		x.emit(plugin.Message{Op: "unsubscribe", ID: t.retained.port, Port: plugin.KindName(t.p.Input().Kind)})
		t.retained = nil
	}
}

func (x *connection) drop(t *transfer) {
	delete(x.links, t.ep)
	if t.subscription() {
		x.releaseRetained(t)
		x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: plugin.KindName(t.p.Input().Kind)})
	} else {
		x.emit(plugin.Message{Op: "close", ID: t.port, Stream: t.serial})
	}
	if t.link != nil {
		_ = t.link.Close()
	}
	if t.model != nil {
		_ = t.model.Close()
	}
}

// 事件只处理当前视图中的具体端口。重选、撤权或重连后不复用旧端口号。
func (x *connection) transferEvent(m plugin.Message) {
	var action struct {
		Stop     string `json:"stop"`
		Receiver string `json:"receiver"`
		Receive  string `json:"receive"`
	}
	if m.ID != "connection" || plugin.Decode(m.Value, &action) != nil {
		return
	}
	if action.Receive != "" {
		// 只允许显式选择尚未提交本机候选的接收项。拒绝或停止订阅不等于申请下行。
		if action.Stop != "" || action.Receiver != "" {
			return
		}
		for _, t := range x.links {
			if t.port == action.Receive && !t.ep.Sending() && t.subscription() && t.revision == 0 && !t.active {
				x.drop(t)
				x.requestNetwork(t.ep)
				x.update()
				return
			}
		}
		return
	}
	if action.Stop == "" {
		return
	}
	for _, t := range x.links {
		if t.port != action.Stop {
			continue
		}
		if action.Receiver == "" {
			x.stop(t, "")
			x.update()
			return
		}
		for id, r := range x.requests {
			if r.ep == t.ep && r.receiver == action.Receiver {
				r.stopping = true
				if err := x.session.Cancel(x.ctx, id); err != nil {
					x.fail(r.ep, r.receiver, "未能确认成员退出，已停止这一路发送。")
					x.stop(t, "")
					x.update()
				}
				return
			}
		}
	}
}

func (x *connection) update() {
	panel := panelState{Phase: "connected", Server: x.address}
	for _, ep := range x.endpoints {
		p := ep.Scope()
		src := p.Topic.Source
		row := flowState{
			Sending: ep.Sending(), Session: src.Session, Track: src.Track, Speaker: src.Speaker, Utterance: src.Utterance,
			Kind: plugin.KindName(p.Topic.Info.Kind), Language: p.Topic.Info.Language, Peer: src.Origin, Audience: p.Audience, Ready: []string{},
		}
		if p.Process != nil {
			row.Model, row.Payment = p.Process.Model, p.Process.Payment
		}
		if row.Sending {
			row.Peer = ""
		}
		for receiver, reason := range x.failures[ep] {
			row.Failures = append(row.Failures, failureState{Receiver: receiver, Reason: reason})
		}
		slices.SortFunc(row.Failures, func(a, b failureState) int { return strings.Compare(a.Receiver, b.Receiver) })
		// 兼容只读取 message 的视图，始终从尚未解决的问题生成提示。
		if panel.Message == "" && len(row.Failures) > 0 {
			panel.Message = row.Failures[0].Reason
		}
		if t := x.links[ep]; t != nil {
			row.ID, row.Channel, row.Active = t.port, t.p.Channel, t.active
			row.LocalOnly = !row.Sending && t.subscription() && t.active
			if row.Sending {
				row.Ready = x.receivers(t, true)
				row.Peer = strings.Join(row.Ready, "、")
			}
			for _, r := range x.requests {
				if r.ep == t.ep && r.ready {
					row.Routes = append(row.Routes, r.route)
				}
			}
			slices.SortFunc(row.Routes, func(a, b routeState) int { return strings.Compare(a.Receiver, b.Receiver) })
		}
		panel.Transfers = append(panel.Transfers, row)
	}
	x.emit.panel(panel)
}
