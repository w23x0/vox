package captiongw

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 多人协作里的模型只看自己处理的原声和目标语种。具体哪些人收到译文
// 由 flowgw 按发布许可、订阅许可和当前选定的路径逐人检查。
func flowTranslation(p flowgw.Permit) (Translation, error) {
	x := p.Process
	if x == nil || x.Input != (routing.Info{Kind: routing.Voice}) || p.Topic.Info.Kind != routing.Captions || p.Topic.Info.Language == "" {
		return Translation{}, stream.ErrForbidden
	}
	s := p.Topic.Source
	return Translation{Route: Route{Session: s.Session, From: s.Origin, Language: p.Topic.Info.Language}, Profile: x.Model, Payment: x.Payment}, nil
}

// Inspect 实现 flowgw.Processor，协商不启动模型、不计费。
func (t *Translator) Inspect(p flowgw.Permit, id stream.TokenID) (routing.Timing, bool, error) {
	tr, err := flowTranslation(p)
	if err != nil {
		return routing.Timing{}, false, err
	}
	m, err := t.model(tr)
	if err != nil {
		return routing.Timing{}, false, err
	}
	return t.timing(tr), !t.available(id, m.spec.AudioIn.Rate), nil
}

// ServeFlow 每次只为一条已批准的上行建立一次模型会话，沿用同一份配额和厂商授权检查。
func (t *Translator) ServeFlow(ctx context.Context, sc *node.ServerConn, p flowgw.Permit, publish func(context.Context, contract.Frame) error) (*contract.Usage, error) {
	tr, err := flowTranslation(p)
	if err != nil || sc.Caller().ID != tr.From || sc.Caller().Grant.Rights != stream.RightFlow|stream.RightTranslate {
		sc.Reject(stream.ErrForbidden)
		return nil, stream.ErrForbidden
	}
	model, err := t.model(tr)
	if err != nil {
		sc.Reject(err)
		return nil, err
	}
	b, err := t.acquire(sc.Caller().Grant, model.spec.AudioIn.Rate)
	if err != nil {
		sc.Reject(err)
		return nil, err
	}
	defer t.release(b)
	ctx, timeout := context.WithTimeoutCause(ctx, time.Duration(t.policy.MaxSessionSeconds)*time.Second, node.ErrLimit)
	defer timeout()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	reply, _ := json.Marshal(offer{Translation: tr, Audio: *model.spec.AudioIn, Target: model.target})
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(wait, node.Welcome{Talk: reply})
	cancel()
	if err != nil {
		return nil, err
	}
	call := translationCall{owner: t, tr: tr, model: model, src: sc.Talk(), receiving: ctx, deliver: publish, budget: b}
	return call.run(ctx, stop)
}

// FlowOptions 同时核对允许的接收范围、模型、额度和是否发送原声。
// 只有受限用户授权需要本机签发令牌的 Tenant、Profile。
type FlowOptions struct {
	Expected   flowgw.Permit
	AllowVoice bool
	Tenant     *engine.Tenant
	Profile    string
}

// OpenFlowTranslation 在获选的上行打开一次。收到 Shared 的其他需求复用它。
func OpenFlowTranslation(ctx context.Context, conn stream.Conn, o node.DialOptions, opt FlowOptions) (*TranslationLink, error) {
	p, err := flowgw.Authorized(o)
	if err != nil {
		conn.Close()
		return nil, err
	}
	tr, err := flowTranslation(p)
	want := opt.Expected
	audience := slices.Clone(want.Audience)
	slices.Sort(audience)
	if err != nil || !opt.AllowVoice || want.Topic != p.Topic || want.Channel != p.Channel || want.Process == nil || *want.Process != *p.Process || !slices.Equal(audience, p.Audience) {
		conn.Close()
		return nil, stream.ErrForbidden
	}
	return openModelLink(ctx, conn, o, TranslationOptions{Expected: tr, AllowVoice: true, Tenant: opt.Tenant, Profile: opt.Profile}, node.OpFlow)
}
