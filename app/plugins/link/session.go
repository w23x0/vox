package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

type request struct {
	ep              *flowgw.Endpoint
	requested       flowgw.Event // 发布方等宿主选好输入和能力后才回应
	exchange        *flowgw.Exchange
	receiver        string
	ready, stopping bool
	attached        bool // 这项需求已随当前或保留的订阅执行过
	route           routeState
}

func (r *request) close() {
	if r.exchange != nil {
		r.exchange.Close()
	}
}

type connection struct {
	config
	ctx       context.Context
	session   *flowgw.Session
	emit      emit
	serial    *uint64
	endpoints flowgw.Endpoints
	links     map[*flowgw.Endpoint]*transfer
	requests  map[string]*request
	events    chan incoming
	failures  map[*flowgw.Endpoint]map[string]string
}

// 重试会更换需求 ID，共享时也会更换端口。只在本次连接的原授权端点内
// 按接收成员记住失败；下行只有本机一项，receiver 留空。
func (x *connection) fail(ep *flowgw.Endpoint, receiver, reason string) {
	if x.failures[ep] == nil {
		x.failures[ep] = make(map[string]string)
	}
	x.failures[ep][receiver] = reason
}

func dial(ctx context.Context, address string) (stream.Conn, error) {
	w, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	return streamws.Dial(w, address)
}

func (c config) serve(ctx context.Context, in <-chan plugin.Message, send emit, serial *uint64) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := dial(ctx, c.address)
	if err != nil {
		return "无法连接节点，请检查地址和网络。"
	}
	s, err := flowgw.Join(ctx, conn, c.session)
	if err != nil {
		return "加入会话失败，请检查设备身份、授权和过期时间。"
	}
	defer s.Close()
	s.EstimateTransport()
	endpoints, err := s.Endpoints(c.grants...)
	if errors.Is(err, flowgw.ErrAmbiguousPermit) {
		return "同一通道存在多张不同的凭证，请明确保留一张。"
	}
	if err != nil {
		return "收发凭证与会话不符，请检查来源、设备和签发节点。"
	}
	x := &connection{
		config: c, ctx: ctx, session: s, emit: send, serial: serial,
		endpoints: endpoints, links: make(map[*flowgw.Endpoint]*transfer), requests: make(map[string]*request),
		events: make(chan incoming, 32), failures: make(map[*flowgw.Endpoint]map[string]string),
	}
	defer func() {
		for _, r := range x.requests {
			r.close()
		}
		for _, t := range x.links {
			x.drop(t)
		}
	}()
	ctrl := make(chan flowgw.Event)
	go func() {
		defer close(ctrl)
		for {
			e, err := s.Recv(ctx)
			if err != nil {
				return
			}
			select {
			case ctrl <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	x.subscribe()
	x.update()
	for {
		select {
		case <-ctx.Done():
			return "连接已结束"
		case m, ok := <-in:
			if !ok {
				return "插件已停止"
			}
			switch m.Op {
			case "event":
				switch command(m) {
				case "disconnect":
					return "已断开，收发权限已收回。"
				case "retry":
					x.subscribe()
					x.update()
				default:
					x.transferEvent(m)
				}
			case "candidates":
				for _, t := range x.links {
					if t.subscription() && t.port == m.ID && t.revision == 0 {
						x.candidates(t, m)
						x.update()
						break
					}
				}
			case "end", "deliver":
				for _, t := range x.links {
					if m.Op == "end" && t.retained != nil && m.ID == t.retained.port {
						x.stop(t, "共享的来源或处理已结束，请重新选择。")
						x.update()
						break
					}
					if !t.subscription() || m.ID != t.port || t.serial != 0 && t.serial != m.Stream {
						continue
					}
					if m.Op == "end" {
						x.stop(t, "这一路订阅已结束，其他连接保持不变。")
						x.update()
					} else if t.ep.Sending() && t.active && x.send(t, m) != nil {
						x.stop(t, "这一路发送已结束，请检查来源、授权、模型和额度。")
						x.update()
					}
					break
				}
			}
		case e, ok := <-ctrl:
			if !ok {
				return "会话已断开。重新连接后请再次选择要发送的内容。"
			}
			if err := x.handle(e); err != nil {
				return "无法继续协商，请确认会话授权。"
			}
			x.update()
		case item := <-x.events:
			t := item.t
			if x.links[t.ep] != t {
				continue
			}
			if item.err != nil {
				var reason string
				if !errors.Is(item.err, io.EOF) {
					reason = "一路传输中断或授权已失效。"
				}
				x.lost(t, reason)
				x.update()
				continue
			}
			data, err := plugin.Value(item.frame)
			if err != nil {
				x.stop(t, "无法读取这一路的编码。")
				x.update()
				continue
			}
			x.emit(plugin.Message{Op: "data", ID: t.port, Stream: t.serial, Value: data})
		}
	}
}

func (x *connection) subscribe() {
	for _, ep := range x.endpoints {
		if ep.Sending() || x.receiving(ep) {
			continue
		}
		if x.compare {
			t := &transfer{ep: ep, p: ep.Scope(), negotiation: rand.Text()}
			x.links[ep] = t
			x.bind(t)
			continue
		}
		x.requestNetwork(ep)
	}
}

func (x *connection) requestNetwork(ep *flowgw.Endpoint) {
	ex, err := ep.Request(x.ctx, x.dial)
	if err != nil {
		x.fail(ep, "", "没有可用的接收通道，请检查网络和授权。")
		return
	}
	x.requests[ex.ID()] = &request{ep: ep, exchange: ex}
}

func (x *connection) dial(ctx context.Context) (stream.Conn, error) {
	return dial(ctx, x.address)
}

func (x *connection) receiving(ep *flowgw.Endpoint) bool {
	for _, r := range x.requests {
		if r.ep == ep {
			return true
		}
	}
	// 控制面已正常结束时，数据连接可能仍有最后一帧。
	return x.links[ep] != nil
}

func (x *connection) offer(e flowgw.Event) error {
	ep, err := x.endpoints.Match(e.Demand)
	if err != nil {
		if errors.Is(err, flowgw.ErrAmbiguousPermit) {
			// 给每份冲突的授权标出同一成员，不替用户选其中一份。
			for _, candidate := range x.endpoints {
				if _, err := (flowgw.Endpoints{candidate}).Match(e.Demand); err == nil {
					x.fail(candidate, e.Demand.Receiver, "同一需求匹配不同的受众或加工授权，已拒绝。请明确选择一组凭证后重新连接。")
				}
			}
		}
		return x.session.Cancel(x.ctx, e.ID)
	}
	x.requests[e.ID] = &request{ep: ep, requested: e, receiver: e.Demand.Receiver}
	x.requestBinding(ep)
	return nil
}

func (x *connection) requestBinding(ep *flowgw.Endpoint) {
	t := x.links[ep]
	if t == nil {
		t = &transfer{ep: ep, p: ep.Scope(), negotiation: rand.Text()}
		x.links[ep] = t
	}
	x.bind(t)
}

// 数据连接先于控制回执结束时，只撤销依赖旧上行的需求。尚未提交候选的
// 接收者从新的空白绑定开始，不能继承旧模型、通道和排队中的帧。
func (x *connection) lost(t *transfer, reason string) {
	x.endTransfer(t, true, reason)
}

func (x *connection) stop(t *transfer, reason string) {
	x.endTransfer(t, false, reason)
}

func (x *connection) endTransfer(t *transfer, keepPending bool, reason string) {
	x.drop(t)
	if reason != "" && !t.ep.Sending() {
		// 正常结束通知可能已移除需求，最后一帧仍有可能出错。
		x.fail(t.ep, "", reason)
	}
	pending := false
	for id, r := range x.requests {
		if r.ep != t.ep {
			continue
		}
		if keepPending && r.exchange == nil && !r.stopping {
			pending = true
			continue
		}
		if reason != "" && r.receiver != "" && !r.stopping {
			x.fail(r.ep, r.receiver, reason)
		}
		r.close()
		_ = x.session.Cancel(x.ctx, id)
		delete(x.requests, id)
	}
	if pending {
		x.requestBinding(t.ep)
	}
}

func (x *connection) handle(e flowgw.Event) error {
	if e.Kind == flowgw.Requested {
		return x.offer(e)
	}
	r := x.requests[e.ID]
	// 主动撤回时，已在路上的提案或确认不能再产生失败提示或清掉旧提示。
	if r == nil || r.stopping && e.Kind != flowgw.Ended {
		return nil
	}
	t := x.links[r.ep]
	switch e.Kind {
	case flowgw.Proposed:
		channel, choice := r.exchange.Match(e)
		if channel == "" {
			if !r.exchange.AtReceiver(e) || !r.ep.Sending() && (t == nil || !t.approval.Allows(choice)) {
				return x.reject(e.ID, r, "提案与本次输入或通道授权不符，已拒绝。")
			}
		} else if r.ep.Sending() {
			// 一次上行只能执行一条相同的本机路径。不能用另一个订阅的
			// 许可改掉正在共享的来源、模型或通道。
			if t == nil || choice == "" || t.choice != "" && (t.choice != choice || t.p.Channel != channel) {
				return x.reject(e.ID, r, "新需求与共享中的处理或通道不符，请重新发起。")
			}
			t.choice, t.p.Channel = choice, channel
		}
		r.route = routeOf(e)
		if err := r.exchange.Accept(x.ctx, e); err != nil {
			return x.reject(e.ID, r, "未能确认本次提案，请检查授权后重试。")
		}
	case flowgw.Ready:
		chosen, err := r.exchange.Ready(e)
		if err != nil {
			return x.reject(e.ID, r, "未能核实已确认的通道，请重新发起。")
		}
		delete(x.failures[r.ep], r.receiver)
		if chosen.AtReceiver && r.ep.Sending() {
			// 本机没有获选的上行。只结束这一成员的发布工作，不等待正文。
			if err := x.session.Finish(x.ctx, e.ID); err != nil {
				return x.reject(e.ID, r, "无法确认本次接收端处理。")
			}
			delete(x.requests, e.ID)
			r.close()
			x.releaseSender(t, r)
			return nil
		}
		r.ready = true
		if chosen.AtReceiver {
			if t == nil || !t.approval.Allows(chosen.Choice) {
				return x.reject(e.ID, r, "本机候选已失效，请重新选择。")
			}
			t.choice = chosen.Choice
			x.activate(t)
		} else if r.ep.Sending() {
			t.data = chosen.Data
			x.activate(t)
		} else {
			if t != nil {
				x.drop(t) // 在开放下行前撤销未获选的本机候选。
			}
			t = &transfer{ep: r.ep, p: chosen.Permit, link: chosen.Link, binding: binding{active: true}}
			x.links[r.ep] = t
			x.open(t, r.route.Total)
		}
	case flowgw.Ended:
		delete(x.requests, e.ID)
		r.close()
		if !r.ep.Sending() {
			if e.Reason == "finished" && t != nil && t.link != nil {
				// 正常结束时以数据连接 EOF 为准。
				return nil
			}
			if t != nil {
				x.drop(t)
			}
		} else {
			x.releaseSender(t, r)
		}
		if reason := endReason(e, r.ep.Sending() || r.stopping); reason != "" {
			x.fail(r.ep, r.receiver, reason)
		}
	}
	return nil
}

// 接收者退出或选中了自己的输入，均不再占用这份上行。
func (x *connection) releaseSender(t *transfer, r *request) {
	if t == nil {
		return
	}
	if len(x.receivers(t, false)) == 0 {
		x.drop(t)
	} else if r.ready && len(x.receivers(t, true)) == 0 {
		x.lost(t, "")
	} else {
		x.refreshBinding(t)
	}
}

func (x *connection) reject(id string, r *request, reason string) error {
	x.fail(r.ep, r.receiver, reason)
	r.stopping = true
	return x.session.Cancel(x.ctx, id)
}

// Reason 是远端原因码。仅 no_route 的 SelectionReason 经本机复算，可直接显示。
func endReason(e flowgw.Event, ignoreCancel bool) string {
	switch e.Reason {
	case "finished":
		return ""
	case "timeout":
		return "等待选择或确认超时，可重新请求接收。"
	case "no_route":
		if e.SelectionReason != "" {
			return e.SelectionReason
		}
		fallthrough
	case "unavailable", "denied":
		return "当前来源、模型或通道不可用，请检查授权和额度后重试。"
	case "offline":
		return "来源或通道已断开，可在恢复后重新请求接收。"
	case "cancelled":
		if ignoreCancel {
			return ""
		}
		return "对方已拒绝或撤回发送，可在确认来源和授权后重试。"
	case "busy", "duplicate":
		return "需求已存在或会话繁忙，请稍后重试。"
	case "too_large":
		return "协商内容过大，请减少候选后重试。"
	default:
		return "这项需求已中断，请检查来源和授权后重试。"
	}
}
