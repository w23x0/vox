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

type transfer struct {
	pathKey
	port   string
	p      flowgw.Permit
	data   node.DialOptions
	link   *flowgw.Link
	model  *captiongw.TranslationLink
	serial uint64 // 接收时为本进程的流号，发送时为宿主本次交付的流号
	rate   int
}
type incoming struct {
	t     *transfer
	frame contract.Frame
	err   error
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

func (x *connection) nextPort() string {
	*x.serial++
	return "flow-" + strconv.FormatUint(*x.serial, 10)
}

func (x *connection) open(t *transfer) {
	t.port = x.nextPort()
	t.serial = *x.serial
	p := t.p
	src := p.Topic.Source
	open := plugin.Message{Op: "open", ID: t.port, Port: kind(p.Topic.Info), Stream: t.serial, Language: p.Topic.Info.Language, Session: src.Session, Track: src.Track, Source: src.Origin, Speaker: src.Speaker}
	if p.Topic.Info.Kind == routing.Voice {
		open.Rate = x.rate
	}
	x.emit(open)
	go x.read(t)
}

func (x *connection) receivers(t *transfer, readyOnly bool) []string {
	peers := []string{}
	for _, r := range x.requests {
		if r.pathKey == t.pathKey && r.receiver != "" && (r.ready || !readyOnly) {
			peers = append(peers, r.receiver)
		}
	}
	slices.Sort(peers)
	return peers
}

// 每次增加接收者都使用新的订阅 ID。旧绑定排队中的 deliver、end 不属于新实例。
func (x *connection) bind(t *transfer) {
	p := t.p
	if t.port != "" {
		x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: kind(p.Input())})
	}
	t.port = x.nextPort()
	t.serial = 0
	target := strings.Join(x.receivers(t, false), "、")
	if p.Process != nil {
		target = "原声交给 " + p.Process.Model + " 代译（服务方额度），" + p.Topic.Info.Language + " 译文给 " + target
	}
	request := plugin.Message{Op: "subscribe", ID: t.port, Port: kind(p.Input()), Language: p.Input().Language, Target: target}
	// 原声转发的采样率在连接设置中已知，绑定时就能排除格式不符的输入。
	// 代译模型的实际采样率要等服务确认，继续在发送前核对。
	if p.Process == nil && p.Input().Kind == routing.Voice {
		request.Rate = x.rate
	}
	x.emit(request)
}

// 只有绑定后实际收到用户选定的内容，才建立上行或打开模型。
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
		if r.pathKey == t.pathKey && r.stopping {
			return nil
		}
	}
	if m.Stream == 0 || t.p.Input().Language != "" && m.Language != t.p.Input().Language {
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
		for id, r := range x.requests {
			if r.pathKey == t.pathKey && r.vote != nil {
				if err := r.exchange.Accept(x.ctx, *r.vote); err != nil {
					_ = x.session.Cancel(x.ctx, id)
				}
				r.vote = nil
			}
		}
	}
	w, cancel := context.WithTimeout(x.ctx, 2*time.Second)
	defer cancel()
	if t.model != nil {
		return t.model.Send(w, f.Data)
	}
	return t.link.Send(w, f)
}

func (x *connection) drop(t *transfer) {
	delete(x.links, t.pathKey)
	if t.ep.Sending() {
		x.emit(plugin.Message{Op: "unsubscribe", ID: t.port, Port: kind(t.p.Input())})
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

// connection 视图可发送 {"stop":"flow-3"}，附带 receiver 时仅撤回该成员。
func (x *connection) stopEvent(m plugin.Message) {
	var action struct {
		Stop     string `json:"stop"`
		Receiver string `json:"receiver"`
	}
	if m.ID != "connection" || plugin.Decode(m.Value, &action) != nil || action.Stop == "" {
		return
	}
	for _, t := range x.links {
		if t.port != action.Stop {
			continue
		}
		if action.Receiver == "" {
			x.stop(t)
			x.update()
			return
		}
		for id, r := range x.requests {
			if r.pathKey == t.pathKey && r.receiver == action.Receiver {
				r.stopping = true
				if err := x.session.Cancel(x.ctx, id); err != nil {
					x.stop(t)
					x.status = "未能确认成员退出，已停止这一路发送。"
					x.update()
				}
				return
			}
		}
	}
}

func (x *connection) update() {
	panel := panelState{Phase: "connected", Server: x.address, Message: x.status}
	for _, ep := range x.endpoints {
		p := ep.Scope()
		src := p.Topic.Source
		row := flowState{
			Sending: ep.Sending(), Session: src.Session, Track: src.Track, Speaker: src.Speaker, Utterance: src.Utterance,
			Kind: kind(p.Topic.Info), Language: p.Topic.Info.Language, Peer: src.Origin, Audience: p.Audience, Ready: []string{},
		}
		if p.Process != nil {
			row.Model, row.Payment = p.Process.Model, p.Process.Payment
		}
		if row.Sending {
			row.Peer = ""
		}
		for k, t := range x.links {
			if k.ep != ep {
				continue
			}
			row.ID, row.Channel, row.Active = t.port, k.channel, true
			if row.Sending {
				row.Ready = x.receivers(t, true)
				row.Peer = strings.Join(row.Ready, "、")
			}
			panel.Transfers = append(panel.Transfers, row)
		}
		if !row.Active {
			panel.Transfers = append(panel.Transfers, row)
		}
	}
	x.emit.panel(panel)
}
