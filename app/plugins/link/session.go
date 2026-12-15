package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 一条协商连接可以同时提出多个接收需求、回应多个发布需求。数据连接按凭证独立开关。
type transfer struct {
	*grant
	link   *flowgw.Link
	model  *captiongw.TranslationLink
	serial uint64
	rate   int
	active bool
}
type incoming struct {
	t     *transfer
	frame contract.Frame
	err   error
}
type connection struct {
	config
	ctx      context.Context
	session  *flowgw.Session
	emit     emit
	serial   *uint64
	links    map[*grant]*transfer
	requests map[string]*grant
	events   chan incoming
	status   string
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
	x := &connection{config: c, ctx: ctx, session: s, emit: send, serial: serial, links: map[*grant]*transfer{}, requests: map[string]*grant{}, events: make(chan incoming, 32)}
	defer func() {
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
	x.page()
	for {
		select {
		case <-ctx.Done():
			return "连接已结束"
		case m, ok := <-in:
			if !ok {
				return "插件已停止"
			}
			switch m.Op {
			case "action":
				switch m.ID {
				case "disconnect":
					return "已断开，收发权限已收回。"
				case "retry":
					x.status = ""
					x.subscribe()
					x.page()
				}
			case "end", "deliver":
				for _, t := range x.links {
					if !t.sender() || m.ID != t.port {
						continue
					}
					if m.Op == "end" || x.send(t, m) != nil {
						x.stop(t)
						x.status = "这一路发送已结束，其他连接保持不变。"
						x.page()
					}
				}
			}
		case e, ok := <-ctrl:
			if !ok {
				return "会话已断开。重新连接后请再次选择要发送的内容。"
			}
			if err := x.handle(e); err != nil {
				return "无法继续协商，请确认会话授权。"
			}
			x.page()
		case item := <-x.events:
			t := item.t
			if x.links[t.grant] != t {
				continue
			}
			if item.err != nil {
				x.stop(t)
				if !errors.Is(item.err, io.EOF) {
					x.status = "一路传输中断或授权已失效。"
				}
				x.page()
				continue
			}
			data, err := plugin.Value(item.frame)
			if err != nil {
				x.stop(t)
				x.status = "无法读取这一路的编码。"
				x.page()
				continue
			}
			x.emit(plugin.Message{Op: "data", ID: t.port, Stream: t.serial, Value: data})
		}
	}
}

func kind(i routing.Info) string {
	switch i.Kind {
	case routing.Captions:
		return "captions"
	case routing.Text:
		return "text"
	case routing.Image:
		return "image"
	case routing.Voice:
		return "voice"
	}
	return ""
}

func (x *connection) page() {
	page := &plugin.Page{Title: "协作已连接", Detail: x.status, Rows: []plugin.Row{{Label: "服务", Text: x.address}}, Actions: []plugin.Action{{ID: "retry", Label: "重试未连接的接收"}, {ID: "disconnect", Label: "断开连接"}}}
	if page.Detail == "" {
		page.Detail = "接收独立运行。需要分享时，在「去向」为指定对象选择来源。"
	}
	for _, g := range x.grants {
		p := g.p
		label, who, state := "接收", p.Topic.Source.Origin, "等待来源"
		if g.sender() {
			label, who, state = "提供", strings.Join(p.Audience, "、"), "等待对方请求"
		}
		if t := x.links[g]; t != nil && t.active {
			state = "接收中"
			if g.sender() {
				state = "已协商，按 Vox 授权发送"
			}
		}
		page.Rows = append(page.Rows, plugin.Row{Label: fmt.Sprintf("%s · %s · %s", label, p.Topic.Source.Track, p.Topic.Info.Language), Text: state + "\n" + who})
		if len(page.Rows) >= 80 {
			break
		}
	}
	x.emit(plugin.Message{Op: "page", Page: page})
}

func (x *connection) drop(t *transfer) {
	delete(x.links, t.grant)
	if t.active {
		if t.sender() {
			x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: kind(t.p.Input())})
		} else {
			x.emit(plugin.Message{Op: "close", ID: t.port, Stream: t.serial})
		}
	}
	if t.link != nil {
		_ = t.link.Close()
	}
	if t.model != nil {
		_ = t.model.Close()
	}
}
func (x *connection) stop(t *transfer) {
	x.drop(t)
	for id, g := range x.requests {
		if g == t.grant {
			_ = x.session.Cancel(x.ctx, id)
			delete(x.requests, id)
		}
	}
}

func (x *connection) subscribe() {
	for _, g := range x.grants {
		if g.sender() || x.links[g] != nil {
			continue
		}
		c, err := dial(x.ctx, x.address)
		if err != nil {
			x.status = "有接收端口未连接。"
			continue
		}
		link, err := flowgw.Open(x.ctx, c, g.data)
		if err != nil {
			x.status = "服务未批准接收，请检查凭证。"
			continue
		}
		p := g.p
		ch := flowgw.Channel{ID: p.Channel, Peer: x.server, Info: p.Topic.Info}
		req := flowgw.Request{Demand: routing.Demand{Source: p.Topic.Source, Receiver: g.data.Identity.ID(), Want: p.Topic.Info}, Receive: flowgw.Resources{Channels: []flowgw.Channel{ch}}}
		id, err := x.session.Request(x.ctx, req)
		if err != nil {
			link.Close()
			x.status = "无法提交接收需求，请检查会话范围。"
			continue
		}
		x.links[g] = &transfer{grant: g, link: link}
		x.requests[id] = g
	}
}

func (x *connection) offer(e flowgw.Event) error {
	for _, g := range x.grants {
		p := g.p
		d := e.Demand
		if !g.sender() || d.Source != p.Topic.Source || d.Want != p.Topic.Info || !slices.Contains(p.Audience, d.Receiver) {
			continue
		}
		// 来源可能是已处理的结果，不能把此前的耗时计作零。
		in := routing.Input{ID: p.Topic.Source.Track, At: p.Topic.Source.Origin, Source: p.Topic.Source, Info: p.Input()}
		ch := flowgw.Channel{ID: p.Channel, Peer: x.server, Info: p.Input()}
		offer := flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{in}, Channels: []flowgw.Channel{ch}}, Tokens: map[string]string{p.Channel: g.data.Token}}
		if err := x.session.Offer(x.ctx, e.ID, offer); err != nil {
			break
		}
		x.requests[e.ID] = g
		return nil
	}
	return x.session.Cancel(x.ctx, e.ID)
}

func (x *connection) handle(e flowgw.Event) error {
	if e.Kind == flowgw.Requested {
		return x.offer(e)
	}
	g := x.requests[e.ID]
	if g == nil {
		return nil
	}
	p := g.p
	switch e.Kind {
	case flowgw.Proposed:
		for _, step := range e.Path.Steps {
			h, ok := step.(routing.Hop)
			if !ok || h.ID != p.Channel {
				continue
			}
			id := g.data.Identity.ID()
			if g.sender() && h.From == id && h.To == x.server && h.Only == p.Input() || !g.sender() && h.From == x.server && h.To == id && h.Only == p.Topic.Info {
				return x.session.Accept(x.ctx, e.ID)
			}
		}
		return x.session.Cancel(x.ctx, e.ID)
	case flowgw.Ready:
		if g.sender() {
			if x.links[g] != nil {
				return nil
			}
			if err := x.upload(g); err != nil {
				x.status = "无法建立发送通道，请检查授权、模型和可用额度。"
				return x.session.Cancel(x.ctx, e.ID)
			}
		} else {
			t := x.links[g]
			if t == nil {
				return x.session.Cancel(x.ctx, e.ID)
			}
			*x.serial++
			t.serial = *x.serial
			src := p.Topic.Source
			open := plugin.Message{Op: "open", ID: g.port, Port: kind(p.Topic.Info), Stream: t.serial, Language: p.Topic.Info.Language, Session: src.Session, Track: src.Track, Source: src.Origin, Speaker: src.Speaker}
			if p.Topic.Info.Kind == routing.Voice {
				open.Rate = x.rate
			}
			t.active = true
			x.emit(open)
			go x.read(t)
		}
	case flowgw.Ended:
		delete(x.requests, e.ID)
		t := x.links[g]
		if t == nil {
			return nil
		}
		// 正常结束时数据连接可能还在交付最后一帧，以数据连接 EOF 为准。
		if !g.sender() && t.active && e.Reason == "finished" {
			return nil
		}
		for _, other := range x.requests {
			if other == g {
				return nil
			}
		}
		x.drop(t)
		if !g.sender() && e.Reason != "finished" {
			x.status = "有来源未上线或未授权，可在对方上线后重试接收。"
		}
	}
	return nil
}

func (x *connection) upload(g *grant) error {
	c, err := dial(x.ctx, x.address)
	if err != nil {
		return err
	}
	t := &transfer{grant: g, active: true}
	p := g.p
	target := strings.Join(p.Audience, "、")
	if p.Process != nil {
		t.model, err = captiongw.OpenFlowTranslation(x.ctx, c, g.data, captiongw.FlowOptions{Expected: p, AllowVoice: true})
		if err != nil {
			return err
		}
		t.rate = t.model.AudioIn().Rate
		target = "原声交给 " + p.Process.Model + " 代译（服务方额度），译文给 " + target
	} else {
		t.link, err = flowgw.Open(x.ctx, c, g.data)
		if err != nil {
			return err
		}
		if p.Input().Kind == routing.Voice {
			t.rate = x.rate
		}
	}
	x.links[g] = t
	x.emit(plugin.Message{Op: "subscribe", ID: g.port, Port: kind(p.Input()), Language: p.Input().Language, Target: target})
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
	if m.Rate != t.rate {
		return node.ErrBadRequest
	}
	f, err := plugin.Frame(kind(t.p.Input()), m.Value)
	if err != nil {
		return err
	}
	if f.Codec == contract.CodecCaption {
		var c contract.Caption
		if plugin.Decode(f.Data, &c) != nil || c.Role != contract.CaptionTarget {
			return nil
		}
	}
	w, cancel := context.WithTimeout(x.ctx, 2*time.Second)
	defer cancel()
	if t.model != nil {
		return t.model.Send(w, f.Data)
	}
	return t.link.Send(w, f)
}
