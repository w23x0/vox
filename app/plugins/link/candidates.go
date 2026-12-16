package main

import (
	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
)

// 把宿主批准的候选原样交给本次端点。增加接收者时仍须沿用共享中的结果和通道。
func (x *connection) candidates(t *transfer, m plugin.Message) {
	var c plugin.Candidates
	if m.Revision == 0 || plugin.Decode(m.Value, &c) != nil || !plugin.ID(c.Input) {
		x.stop(t, "无法读取本机授权的候选。")
		return
	}
	if t.choice != "" && !c.Allows(t.choice) {
		x.reselect(t, "请为新增接收者选择与共享中相同的来源和处理，或停止后重新发起。")
		return
	}
	t.revision, t.approval = m.Revision, c
	ep := t.ep
	if !ep.Sending() {
		// 宿主已对照完整来源核准本次输入。这里只转交本机别名，不接收正文。
		ex, err := ep.RequestCandidates(x.ctx, x.dial, t.p.Topic.Source, c)
		if err != nil {
			x.stop(t, "无法提交本机候选或登记接收通道，请检查输入和授权。")
			return
		}
		x.requests[ex.ID()] = &request{ep: ep, exchange: ex}
		return
	}
	if t.p.Channel != "" {
		selected, err := ep.OnChannel(t.p.Channel)
		if err != nil {
			x.stop(t, "原上行已失效，请重新选择。")
			return
		}
		ep = selected
	}
	for id, r := range x.requests {
		if r.ep != t.ep || r.exchange != nil || r.stopping {
			continue
		}
		ex, err := ep.OfferCandidates(x.ctx, r.requested, c, t.choice)
		if err != nil {
			_ = x.reject(id, r, "无法提交本机能力和候选通道，请检查授权。")
			continue
		}
		r.exchange = ex
	}
	x.activate(t)
}

func (x *connection) reselect(t *transfer, reason string) {
	for _, r := range x.requests {
		if r.ep == t.ep && !r.attached && !r.stopping {
			x.fail(r.ep, r.receiver, reason)
		}
	}
	x.bind(t)
}

// 同一上行的第一帧也须等全部当前接收者确认。旧订阅、旧确认以及正在
// 退出的成员都不能触发启动。激活后才接收宿主的正文。
func (x *connection) activate(t *transfer) {
	if t.active || t.revision == 0 || t.choice == "" {
		return
	}
	ready := false
	for _, r := range x.requests {
		if r.ep == t.ep {
			if !r.ready || r.stopping {
				return
			}
			ready = true
		}
	}
	if !ready {
		return
	}
	if !t.approval.Allows(t.choice) {
		x.reselect(t, "当前候选与已确认的处理不符，请重新选择。")
		return
	}
	t.active = true
	for _, r := range x.requests {
		if r.ep == t.ep && !r.attached {
			r.attached = true
			// Ready 后仍可能因共享名单变化要求重新选择。
			delete(x.failures[r.ep], r.receiver)
		}
	}
	x.emit(plugin.Message{Op: "activate", ID: t.port, Revision: t.revision, Choice: t.choice})
	x.releaseRetained(t)
}

type routeState struct {
	Receiver   string           `json:"receiver"`
	Reason     string           `json:"reason"`
	Input      routing.Timing   `json:"input"`
	Processing []routing.Timing `json:"processing,omitempty"`
	Transport  []routing.Delay  `json:"transport"`
	Total      routing.Timing   `json:"total"`
}

func routeOf(e flowgw.Event) routeState {
	out := routeState{Receiver: e.Demand.Receiver, Reason: e.SelectionReason, Input: e.Path.Input.Elapsed, Total: e.Timing}
	for _, step := range e.Path.Steps {
		switch s := step.(type) {
		case routing.Hop:
			out.Transport = append(out.Transport, s.Delay)
		case routing.Model:
			out.Processing = append(out.Processing, s.Elapsed)
		}
	}
	return out
}
