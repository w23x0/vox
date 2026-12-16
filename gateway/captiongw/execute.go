package captiongw

import (
	"context"
	"errors"
	"io"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Dial 只用来连接这一条已获准的服务器上行。
type Dial func(context.Context) (stream.Conn, error)

// Execution 按协商时的别名绑定本机资源。Voices 和 Existing 用输入 ID，Models
// 用本机模型 ID，Links、Dial 和 UserGrants 用通道 ID。缺少所选资源就停止。
// 直传时双方提供已认证的 Link。经服务器传输时接收方先订阅，发送方提供 Dial。
type Execution struct {
	Voices     map[string]Voice
	Models     map[string]LocalModel
	Existing   map[string]<-chan Snapshot
	Display    Display
	Links      map[string]*Link
	Dial       map[string]Dial
	UserGrants map[string]LocalModel // 仅用于受限用户代译
}

// Run 在本机执行协商结果，绝不换路、重放原声或更换付款方。失败或断线要重新协商。
// 链路与协商的生命周期分开。双方完成或主动退出时由调用方关闭 Agreement。
func (a *Agreement) Run(e Execution) error {
	if !a.used.CompareAndSwap(false, true) {
		return ErrExecuted
	}
	if cause := context.Cause(a.ctx); cause != nil {
		return cause
	}
	if err := a.execute(e); err != nil {
		_ = a.Close()
		return err
	}
	return a.Finish()
}

// 只取路径在本机的步骤。字幕协议中的本机输入来自已取得的副本或一条
// 字幕下行，可以在本地处理一次，最后交给本机显示或一条获准的上行。
func (a *Agreement) execute(e Execution) error {
	me := a.identity.ID()
	in := a.path.Input
	var send, recv routing.Hop
	var local routing.Model
	for _, step := range a.path.Steps {
		switch s := step.(type) {
		case routing.Hop:
			if s.From == me {
				send = s
			}
			if s.To == me {
				recv = s
			}
		case routing.Model:
			if s.At == me {
				local = s
			}
		default:
			return node.ErrNoRoute
		}
	}
	if recv.ID != "" {
		server := recv.From
		if server == a.proposal.Pair.From {
			// 端到端字幕入口由接收端本机认证。
			server = me
		}
		link := e.Links[recv.ID]
		if recv.Supports != routing.Captions || !a.matches(link, server) {
			return stream.ErrForbidden
		}
		return a.display(link, e.Display)
	}
	if in.At != me {
		// 对端已取得输入，自己无需采集、发送或调用。
		if a.sender && in.At == a.proposal.Pair.To && send.ID == "" && local.Name == "" {
			return nil
		}
		return node.ErrNoRoute
	}
	if send.Supports == routing.Voice {
		return a.sendVoice(e, send)
	}
	produce, err := a.producer(e, local)
	if err != nil {
		return err
	}
	if send.ID == "" {
		if a.sender || e.Display == nil {
			return contract.ErrBadInput
		}
		return produce(a.ctx, e.Display)
	}
	if send.Supports != routing.Captions {
		return node.ErrNoRoute
	}
	link := e.Links[send.ID]
	if send.To == a.proposal.Service.ID {
		conn, err := a.dial(e, send)
		if err != nil {
			return err
		}
		link, err = Open(a.ctx, conn, node.DialOptions{Identity: a.identity, Token: a.token})
		if err != nil {
			return err
		}
	} else if !a.matches(link, send.To) {
		return stream.ErrForbidden
	}
	return a.sendCaptions(produce, link)
}

func (a *Agreement) dial(e Execution, ch routing.Hop) (stream.Conn, error) {
	dial := e.Dial[ch.ID]
	if dial == nil || ch.To != a.proposal.Service.ID || a.token == "" {
		return nil, node.ErrNoRoute
	}
	return dial(a.ctx)
}

func (a *Agreement) sendVoice(e Execution, ch routing.Hop) error {
	in := a.path.Input
	voice := e.Voices[in.ID]
	if in.Info.Kind != routing.Voice || voice.Source != in.Source || voice.Frames == nil {
		return contract.ErrBadInput
	}
	access, ok := a.proposal.Service.Access[ch.ID]
	tr := Translation{Route: a.proposal.Route(), Profile: access.Profile, Payment: access.Payment}
	if !ok || !tr.validModel() || access.AtLimit {
		return stream.ErrForbidden
	}
	opt := TranslationOptions{Expected: tr, AllowVoice: true}
	if tr.Payment == routing.Delegated {
		grant := e.UserGrants[ch.ID]
		if grant.Tenant == nil || grant.Profile == "" {
			return stream.ErrForbidden
		}
		opt.Tenant, opt.Profile = grant.Tenant, grant.Profile
	}
	o := node.DialOptions{Identity: a.identity, Token: a.token}
	binding, err := opt.authorize(o)
	if err != nil {
		return err
	}
	conn, err := a.dial(e, ch)
	if err != nil {
		return err
	}
	link, err := openModelLink(a.ctx, conn, o, tr, binding, node.OpTranslate)
	if err != nil {
		return err
	}
	defer link.Close()
	if voice.Format != link.AudioIn() {
		return contract.ErrBadInput
	}
	return sendUntilDone(a.ctx, func(ctx context.Context) error {
		_, err := link.Wait(ctx)
		return err
	}, func(ctx context.Context) error {
		sent := false
		for {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case data, ok := <-voice.Frames:
				if !ok {
					if !sent {
						return contract.ErrBadInput
					}
					return link.End(ctx)
				}
				if err := link.Send(ctx, data); err != nil {
					return err
				}
				sent = true
			}
		}
	})
}

func (a *Agreement) matches(link *Link, server string) bool {
	return link != nil && link.server == server && link.route == a.proposal.Route() && link.sender == a.sender
}

func (a *Agreement) display(link *Link, display Display) error {
	defer link.Close()
	if display == nil {
		return contract.ErrBadInput
	}
	d := a.proposal.Demand()
	for {
		cap, err := link.Recv(a.ctx)
		if err == io.EOF {
			return nil
		}
		if cause := context.Cause(a.ctx); cause != nil {
			return cause
		}
		if err != nil {
			return err
		}
		if err = display(a.ctx, Snapshot{Source: d.Source, Language: d.Want.Language, Caption: cap}); err != nil {
			return err
		}
	}
}

type produceCaptions func(context.Context, Display) error

// 同一份本机输出既可以直接显示，也可以发到选中的字幕端点。
func (a *Agreement) producer(e Execution, model routing.Model) (produceCaptions, error) {
	in := a.path.Input
	d := a.proposal.Demand()
	if model.Name != "" {
		voice := e.Voices[in.ID]
		if voice.Source != d.Source || voice.Frames == nil {
			return nil, contract.ErrBadInput
		}
		binding, ok := e.Models[model.Name].bind(d.Want.Language, voice.Format)
		if !ok || model.Payment != routing.Own {
			return nil, node.ErrNoRoute
		}
		return func(ctx context.Context, out Display) error {
			return translateBound(ctx, voice, d.Want.Language, binding, out)
		}, nil
	}
	existing := e.Existing[in.ID]
	if in.Info != d.Want || existing == nil {
		return nil, contract.ErrBadInput
	}
	return func(ctx context.Context, out Display) error {
		for {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case s, ok := <-existing:
				if !ok {
					return nil
				}
				if s.Source != d.Source || s.Language != d.Want.Language || s.Caption.Role != contract.CaptionTarget || s.Caption.ID == "" {
					return stream.ErrForbidden
				}
				if err := out(ctx, s); err != nil {
					return err
				}
			}
		}
	}, nil
}

func (a *Agreement) sendCaptions(produce produceCaptions, link *Link) error {
	defer link.Close()
	return sendUntilDone(a.ctx, func(ctx context.Context) error {
		_, err := link.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		return err
	}, func(ctx context.Context) error {
		if err := produce(ctx, func(ctx context.Context, s Snapshot) error { return link.Send(ctx, s.Caption) }); err != nil {
			return err
		}
		return link.End(ctx)
	})
}

// 在模型等待下一帧时也要及时处理停用、撤权、接收端退出。正常发送完继续等最后确认。
func sendUntilDone(ctx context.Context, wait, send func(context.Context) error) error {
	live, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	done := make(chan error, 1)
	go func() {
		err := wait(live)
		if err != nil {
			stop(err)
		}
		done <- err
	}()
	if err := send(live); err != nil {
		if cause := context.Cause(live); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
		return err
	}
	select {
	case err := <-done:
		return err
	case <-live.Done():
		return context.Cause(live)
	}
}
