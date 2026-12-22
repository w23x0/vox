package desktop

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/app/plugin"
)

// pendingOutput 是等对方确认的一次选择。确认前不启动模型、不交付正文。
type pendingOutput struct {
	deliveryPlan
	choice, source string
}

// alias 是给对方看的匿名编号。同一进程在同一场协商里重新申请同一条路，编号不变，方便核对共享；
// 对方猜出模型名和流编号也算不出它。
func (r *process) alias(scope string, input *liveStream, t *translator) string {
	if r.aliasKey == nil {
		r.aliasKey = []byte(rand.Text())
	}
	mac := hmac.New(sha256.New, r.aliasKey)
	fmt.Fprintf(mac, "%q/%d", scope, input.ID)
	if t != nil {
		fmt.Fprintf(mac, "/%q/%q/%d/%s", t.key.model, t.key.language, t.key.generation, t.outputKind())
	}
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (h *pluginHost) proposeOutput(r *process, sub *subscription, plan deliveryPlan, source string) error {
	in := plan.input
	offer := plugin.Candidates{Input: r.alias(sub.negotiation, in, nil), Info: in.info(), Elapsed: in.elapsed()}
	p := &pendingOutput{plan, offer.Input, source}
	if t := plan.t; t != nil {
		p.choice = r.alias(sub.negotiation, in, t)
		offer.Options = []plugin.Option{{ID: p.choice, Elapsed: in.samples[sampleKey{t.key, t.outputKind()}].Current()}}
	}
	value, err := json.Marshal(offer)
	if err != nil {
		return errors.New("无法描述本机候选")
	}
	sub.pending, sub.revision, sub.problem = p, h.number(), ""
	h.queue(r, delivery{msg: plugin.Message{Op: "candidates", ID: sub.port.ID, Revision: sub.revision, Value: value}, sub: sub, revision: sub.revision})
	h.signal()
	return nil
}

// 在 h.mu 内一次性消耗本次选择。迟到的确认不影响新订阅，当前版本也不能
// 用未提供的编号启动处理。执行和登记交付在同一把锁内，避免漏掉首帧。
func (h *pluginHost) activateOutput(r *process, m plugin.Message) error {
	sub := r.requests[m.ID]
	if sub == nil || sub.pending == nil || sub.revision != m.Revision {
		return nil
	}
	p := sub.pending
	fail := func(problem string) error {
		h.unbind(r, sub)
		sub.problem = problem
		h.signal()
		return nil
	}
	if m.Choice != p.choice || h.closed || p.input.closed || r.ctx.Err() != nil {
		return fail("候选或来源已失效，请重新选择")
	}
	result, err := h.startDelivery(p.deliveryPlan)
	if err != nil {
		return fail(err.Error())
	}
	h.attach(r, sub, result, p.source)
	return nil
}
