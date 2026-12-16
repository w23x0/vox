package main

import (
	"slices"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
)

// 一次获准的本机处理可有多步。宿主只公开其输入、总耗时和不可拆分的别名。
// 输出以已签发的上行范围为准。不能用本机模型替换服务端加工，反之亦然。
func (x *connection) candidates(t *transfer, m plugin.Message) {
	var c plugin.Candidates
	if m.Revision == 0 || plugin.Decode(m.Value, &c) != nil || !plugin.ID(c.Input) {
		x.stop(t, "无法读取本机授权的候选。")
		return
	}
	if t.choice != "" && !containsChoice(c, t.choice) {
		x.reselect(t, "请为新增接收者选择与共享中相同的来源和处理，或停止后重新发起。")
		return
	}
	t.revision, t.approval = m.Revision, c
	src := t.p.Topic.Source
	input := routing.Input{ID: c.Input, At: src.Origin, Source: src, Info: c.Info, Elapsed: c.Elapsed}
	var models []routing.Model
	if len(c.Options) == 0 {
		// 未限定语种的原样传送仍按凭证声明，不能更换信息类型。
		want := t.p.Input()
		if input.Info.Kind != want.Kind || want.Language != "" && input.Info.Language != want.Language {
			x.stop(t, "来源与上行授权不符。")
			return
		}
		input.Info = want
	}
	for _, o := range c.Options {
		if t.choice != "" && o.ID != t.choice {
			continue
		}
		models = append(models, routing.Model{At: src.Origin, Name: o.ID, Input: c.Info, Output: t.p.Input(),
			Payment: routing.Own, Authorized: true, Available: true, Elapsed: o.Elapsed})
	}
	ep := t.ep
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
		ex, err := ep.OfferLocal(x.ctx, r.requested, []routing.Input{input}, models)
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

func containsChoice(c plugin.Candidates, id string) bool {
	if len(c.Options) == 0 {
		return id == c.Input
	}
	return slices.ContainsFunc(c.Options, func(o plugin.Option) bool { return id == o.ID })
}

func localChoice(path routing.Path) string {
	if len(path.Steps) == 0 {
		return ""
	}
	switch first := path.Steps[0].(type) {
	case routing.Hop:
		return path.Input.ID
	case routing.Model:
		if len(path.Steps) > 1 {
			if _, ok := path.Steps[1].(routing.Hop); ok {
				return first.Name
			}
		}
	}
	return ""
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
	if !containsChoice(t.approval, t.choice) {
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
