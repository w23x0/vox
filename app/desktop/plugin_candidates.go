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
	"github.com/w23x0/Vox/routing"
)

// 准备阶段只保存本次已批准的路径。不同的本机步骤可能有相同的信息类型，
// 但采样率、配置或参数不同，不能把各路径拆散后让对方任意重组。
type pendingOutput struct {
	plan    *localPlan
	choices map[string]int
}

// 同一进程在同一场协商中重新申请同一条路，别名不变，方便核对共享。
// 对方无法通过猜测模型名称、配置和本机流号复算别名。
func (r *process) alias(scope string, p routing.Path, byModel map[routing.Model]localTransform) string {
	if r.aliasKey == nil {
		r.aliasKey = []byte(rand.Text())
	}
	mac := hmac.New(sha256.New, r.aliasKey)
	fmt.Fprintf(mac, "%s/%s", scope, p.ID())
	for _, step := range p.Steps {
		t := byModel[step.(routing.Model)]
		fmt.Fprintf(mac, "/%d/%d/%q", t.inputRate, t.rate, t.variant)
		if t.config != nil {
			fmt.Fprintf(mac, "/%q/%d", t.config.generation, t.generation)
		}
	}
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (h *pluginHost) proposeOutput(r *process, sub *subscription, plan *localPlan) error {
	p := &pendingOutput{plan: plan, choices: make(map[string]int)}
	in := plan.decision.Paths[plan.decision.Index].Input
	offer := plugin.Candidates{
		Input: r.alias(sub.negotiation, routing.Path{Input: in}, nil), Info: in.Info, Elapsed: in.Elapsed,
	}
	for i, path := range plan.decision.Paths {
		if path.Excluded != "" {
			continue
		}
		if len(path.Steps) == 0 {
			p.choices[offer.Input] = i
			continue
		}
		id := r.alias(sub.negotiation, path.Path, plan.byModel)
		elapsed := path.Steps[0].(routing.Model).Elapsed
		for _, step := range path.Steps[1:] {
			elapsed = elapsed.Add(step.(routing.Model).Elapsed)
		}
		if !elapsed.Valid() {
			return errors.New("本机处理时间无效")
		}
		p.choices[id] = i
		offer.Options = append(offer.Options, plugin.Option{ID: id, Elapsed: elapsed})
	}
	value, err := json.Marshal(offer)
	if err != nil || len(value) > plugin.MaxLine-256 {
		return errors.New("本机候选过多")
	}
	sub.pending, sub.revision, sub.problem = p, h.number(), ""
	h.queue(r, delivery{msg: plugin.Message{Op: "candidates", ID: sub.port.ID, Revision: sub.revision, Value: value}, sub: sub, revision: sub.revision})
	h.signal()
	return nil
}

// 在 h.mu 内一次性消耗本次授权。迟到的确认不影响新订阅，当前版本也不能
// 用未提供的路径启动处理。执行和登记交付在同一把锁内，避免漏掉首帧。
func (h *pluginHost) activateOutput(r *process, m plugin.Message) error {
	sub := r.requests[m.ID]
	if sub == nil || sub.pending == nil || sub.revision != m.Revision {
		return nil
	}
	p := sub.pending
	index, ok := p.choices[m.Choice]
	in := p.plan.input
	if !ok || h.closed || in.closed || h.streams[in.ID] != in || r.ctx.Err() != nil {
		sub.problem = "候选或来源已失效，请重新选择"
		h.unbind(r, sub)
		h.signal()
		return nil
	}
	reason := p.plan.decision.Paths[index].String()
	if index == p.plan.decision.Index {
		reason = p.plan.decision.Reason
	}
	result, err := h.activate(p.plan, index, "协商已确认，"+reason)
	if err != nil {
		sub.problem = err.Error()
		h.unbind(r, sub)
		h.signal()
		return nil
	}
	result.exposeLocked()
	h.attachOutput(r, sub, result)
	return nil
}
