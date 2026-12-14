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

// Execution 是本机的输入输出。执行器只读取选中路线需要的项。
// 直连时双方提供已认证的 Direct。服务端送字幕时听者先建好 Receive，
// 发声者的 Dial 只在获准经服务端传输时才会调用。
type Execution struct {
	Voice     Voice
	Model     LocalModel
	Existing  <-chan Snapshot
	Display   Display
	Direct    *Link
	Receive   *Link
	Dial      func(context.Context) (stream.Conn, error)
	UserGrant LocalModel // 仅受限用户代译使用，与本机翻译模型分开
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

func (a *Agreement) execute(e Execution) error {
	p := a.proposal
	if a.choice == routing.Game {
		if a.sender {
			return nil
		}
		if e.Voice.Source != p.Demand().Source {
			return contract.ErrBadInput
		}
		return TranslateLocal(a.ctx, e.Voice, p.Need.Language, e.Model, e.Display)
	}
	if a.choice == routing.Direct {
		if !a.matches(e.Direct, p.Pair.To) {
			return stream.ErrForbidden
		}
		if a.sender {
			return a.sendCaptions(e, e.Direct)
		}
		return a.display(e.Direct, e.Display)
	}
	if !a.sender {
		if !a.matches(e.Receive, p.Service.ID) {
			return stream.ErrForbidden
		}
		return a.display(e.Receive, e.Display)
	}
	if e.Dial == nil {
		return node.ErrNoRoute
	}
	if a.choice == routing.Translate && (e.Voice.Source != p.Demand().Source || e.Voice.Frames == nil) {
		return contract.ErrBadInput
	}
	conn, err := e.Dial(a.ctx)
	if err != nil {
		return err
	}
	o := node.DialOptions{Identity: a.identity, Token: a.token}
	if a.choice == routing.Relay {
		link, err := Open(a.ctx, conn, o)
		if err != nil {
			return err
		}
		return a.sendCaptions(e, link)
	}
	tr := Translation{Route: p.Route(), Profile: p.Service.Profile, Payment: p.Service.Payment}
	opt := TranslationOptions{Expected: tr, AllowVoice: p.Speaker.SendVoice}
	if tr.Payment == routing.Delegated {
		opt.Tenant, opt.Profile = e.UserGrant.Tenant, e.UserGrant.Profile
	}
	link, err := OpenTranslation(a.ctx, conn, o, opt)
	if err != nil {
		return err
	}
	defer link.Close()
	if e.Voice.Format != link.AudioIn() {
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
			case data, ok := <-e.Voice.Frames:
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
		if err = display(a.ctx, Snapshot{Source: d.Source, Language: d.Language, Caption: cap}); err != nil {
			return err
		}
	}
}

func (a *Agreement) sendCaptions(e Execution, link *Link) error {
	defer link.Close()
	d := a.proposal.Demand()
	return sendUntilDone(a.ctx, func(ctx context.Context) error {
		_, err := link.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		return err
	}, func(ctx context.Context) error {
		send := func(ctx context.Context, s Snapshot) error {
			if s.Source != d.Source || s.Language != d.Language {
				return stream.ErrForbidden
			}
			return link.Send(ctx, s.Caption)
		}
		if a.proposal.Speaker.Existing {
			if e.Existing == nil {
				return contract.ErrBadInput
			}
			for {
				select {
				case <-ctx.Done():
					return context.Cause(ctx)
				case s, ok := <-e.Existing:
					if !ok {
						return link.End(ctx)
					}
					if err := send(ctx, s); err != nil {
						return err
					}
				}
			}
		}
		if e.Voice.Source != d.Source {
			return contract.ErrBadInput
		}
		if err := TranslateLocal(ctx, e.Voice, d.Language, e.Model, send); err != nil {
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
