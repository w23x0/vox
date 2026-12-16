package main

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 只有本次连接、同一端点、同一获选上行的接收者能共用一次发送。
type pathKey struct {
	ep      *flowgw.Endpoint
	channel string
}
type request struct {
	pathKey
	exchange *flowgw.Exchange
	receiver string
	ready    bool
	stopping bool
	vote     *flowgw.Event
}
type connection struct {
	config
	ctx       context.Context
	session   *flowgw.Session
	emit      emit
	serial    *uint64
	endpoints flowgw.Endpoints
	links     map[pathKey]*transfer
	requests  map[string]*request
	events    chan incoming
	status    string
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
		endpoints: endpoints, links: make(map[pathKey]*transfer), requests: make(map[string]*request),
		events: make(chan incoming, 32),
	}
	defer func() {
		for _, r := range x.requests {
			r.exchange.Close()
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
					x.status = ""
					x.subscribe()
					x.update()
				default:
					x.stopEvent(m)
				}
			case "end", "deliver":
				for _, t := range x.links {
					if !t.ep.Sending() || m.ID != t.port || t.serial != 0 && t.serial != m.Stream {
						continue
					}
					if m.Op == "end" {
						x.stop(t)
						x.status = "这一路发送已结束，其他连接保持不变。"
						x.update()
					} else if x.send(t, m) != nil {
						x.stop(t)
						x.status = "这一路发送已结束，请检查来源、授权、模型和额度。"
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
			if x.links[t.pathKey] != t {
				continue
			}
			if item.err != nil {
				x.stop(t)
				if !errors.Is(item.err, io.EOF) {
					x.status = "一路传输中断或授权已失效。"
				}
				x.update()
				continue
			}
			data, err := plugin.Value(item.frame)
			if err != nil {
				x.stop(t)
				x.status = "无法读取这一路的编码。"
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
		ex, err := ep.Request(x.ctx, func(ctx context.Context) (stream.Conn, error) {
			return dial(ctx, x.address)
		})
		if err != nil {
			x.status = "没有可用的接收通道，请检查网络和授权。"
			continue
		}
		x.requests[ex.ID()] = &request{pathKey: pathKey{ep: ep}, exchange: ex}
	}
}

func (x *connection) receiving(ep *flowgw.Endpoint) bool {
	for _, r := range x.requests {
		if r.ep == ep {
			return true
		}
	}
	// 控制面已正常结束时，数据连接可能仍有最后一帧。
	for k := range x.links {
		if k.ep == ep {
			return true
		}
	}
	return false
}

func (x *connection) offer(e flowgw.Event) error {
	ep, err := x.endpoints.Match(e.Demand)
	if err != nil {
		if errors.Is(err, flowgw.ErrAmbiguousPermit) {
			x.status = "同一需求匹配不同的受众或加工授权，已拒绝。请明确选择一组凭证后重新连接。"
		}
		return x.session.Cancel(x.ctx, e.ID)
	}
	// 用户可能选的是已经加工过的来源，此前耗时未知。
	ex, err := ep.Offer(x.ctx, e, routing.Timing{})
	if err != nil {
		x.status = "无法提交这一路的候选通道，请检查授权。"
		return x.session.Cancel(x.ctx, e.ID)
	}
	x.requests[e.ID] = &request{pathKey: pathKey{ep: ep}, exchange: ex, receiver: e.Demand.Receiver}
	return nil
}

func (x *connection) handle(e flowgw.Event) error {
	if e.Kind == flowgw.Requested {
		return x.offer(e)
	}
	r := x.requests[e.ID]
	if r == nil {
		return nil
	}
	switch e.Kind {
	case flowgw.Proposed:
		r.channel = r.exchange.Channel(e)
		if r.channel == "" {
			return x.session.Cancel(x.ctx, e.ID)
		}
		if t := x.links[r.pathKey]; t != nil && r.ep.Sending() {
			// 新成员不能沿用之前的绑定。已有数据在途时，等用户为新名单
			// 选择来源之后再投票，避免服务先把正在处理的结果交给新成员。
			x.bind(t)
			if t.link != nil || t.model != nil {
				r.vote = &e
				return nil
			}
		}
		if err := r.exchange.Accept(x.ctx, e); err != nil {
			return x.session.Cancel(x.ctx, e.ID)
		}
	case flowgw.Ready:
		chosen, err := r.exchange.Ready(e)
		if err != nil {
			return x.session.Cancel(x.ctx, e.ID)
		}
		r.ready = true
		if x.links[r.pathKey] != nil {
			return nil
		}
		t := &transfer{pathKey: r.pathKey, p: chosen.Permit, data: chosen.Data, link: chosen.Link}
		x.links[r.pathKey] = t
		if r.ep.Sending() {
			x.bind(t)
		} else {
			x.open(t)
		}
	case flowgw.Ended:
		delete(x.requests, e.ID)
		r.exchange.Close()
		t := x.links[r.pathKey]
		if !r.ep.Sending() {
			if e.Reason != "finished" {
				x.status = "有来源未上线或未授权，可在对方上线后重试接收。"
			} else if t != nil {
				// 正常结束时以数据连接 EOF 为准。
				return nil
			}
		}
		if t != nil && len(x.receivers(t, true)) == 0 {
			x.drop(t)
			// 等待新绑定的提案不能继承已关闭的上行。重新协商时会申请新的订阅。
			for id, other := range x.requests {
				if other.pathKey == t.pathKey && other.vote != nil {
					_ = x.session.Cancel(x.ctx, id)
				}
			}
		}
	}
	return nil
}

func (x *connection) stop(t *transfer) {
	x.drop(t)
	for id, r := range x.requests {
		if r.pathKey == t.pathKey {
			r.exchange.Close()
			_ = x.session.Cancel(x.ctx, id)
			delete(x.requests, id)
		}
	}
}
