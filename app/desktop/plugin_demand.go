package desktop

import (
	"errors"

	"github.com/w23x0/Vox/app/plugin"
)

func (s *subscription) info() RequestInfo {
	i := RequestInfo{UsePersonalLanguage: s.personal, Port: s.port, Language: s.language, Target: s.target,
		Revision: s.revision, Stream: s.stream, Problem: s.problem, Rate: s.rate, Source: s.source, Translate: s.model}
	switch {
	case s.pending != nil:
		i.Input, i.Pending = s.pending.input.ID, true
		if s.pending.t != nil {
			i.Model = s.pending.t.key.model
		}
	case s.result != nil:
		i.Input = s.result.input.ID
		if s.result.output != nil {
			i.Model = s.result.output.call.key.model
		}
	case s.required != nil:
		i.Input = s.required.ID
	}
	return i
}

// requestRef 指向插件的一份需求。需求改过就换版本，旧的选择随之作废。
type requestRef struct {
	ID, Port string
	Revision uint64
}

// lookup 在 h.mu 内找到需求。核对来源到登记之间不能让新的需求或进程沿用旧选择。
func (h *pluginHost) lookup(ref requestRef) (*process, *subscription, error) {
	p := h.plugins[ref.ID]
	if h.closed || p == nil || p.run == nil || p.run.ctx.Err() != nil {
		return nil, nil, errors.New("插件已停止")
	}
	sub := p.run.requests[ref.Port]
	if sub == nil || sub.revision != ref.Revision {
		return nil, nil, errors.New("接收目标已改变，请重新选择")
	}
	return p.run, sub, nil
}

// bind 把来源接给一份需求。t 是需要翻译时用的，source 是用户选的来源，供窗口显示。
func (h *pluginHost) bind(ref requestRef, input *liveStream, t *translator, source string) error {
	h.mu.Lock()
	r, sub, err := h.lookup(ref)
	if err == nil && input.closed {
		err = errors.New("这一路内容已结束")
	}
	if err == nil && sub.personal && sub.language == "" {
		err = errNoPersonalLanguage
	}
	if err == nil && sub.required != nil && sub.required != input {
		err = errors.New("输入与插件本次请求不符")
	}
	if err == nil && sub.negotiation != "" && (sub.pending != nil || sub.result != nil) {
		err = errors.New("这次协商已选择来源，请先撤销原绑定")
	}
	var plan deliveryPlan
	if err == nil {
		plan, err = sub.plan(input, t)
	}
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if sub.negotiation != "" {
		defer h.mu.Unlock()
		return h.proposeOutput(r, sub, plan, source)
	}
	result, err := h.startDelivery(plan)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	// 先拿到新的再放掉旧的，来源和模型都没变时不会停掉重开。
	done := h.unbind(r, sub)
	if result.stream.closed || r.ctx.Err() != nil {
		h.release(result)
		h.mu.Unlock()
		return errors.New("插件或所选来源已停止")
	}
	h.attach(r, sub, result, source)
	h.mu.Unlock()
	if done != nil {
		<-done
	}

	// 打开模型不占宿主锁，这期间需求可能已经变了。
	err = result.ready()
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		problem := explainModelError(err)
		if sub.result == result {
			h.unbind(r, sub)
			sub.problem = problem
			h.signal()
		}
		return errors.New(problem)
	}
	if sub.result != result {
		return errors.New("订阅已变更或停止")
	}
	return nil
}

// revoke 撤销来源。需求还在，换了版本，尚未登记完的旧选择一起作废。
func (h *pluginHost) revoke(ref requestRef) error {
	h.mu.Lock()
	r, sub, err := h.lookup(ref)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if sub.stream == 0 && sub.pending == nil {
		sub.revision = h.number()
		if sub.negotiation != "" {
			// 还没选择来源时也能明确拒绝，不必等对方的协商超时。
			h.queue(r, delivery{msg: plugin.Message{Op: "end", ID: sub.port.ID}})
		}
	}
	sub.problem = ""
	done := h.unbind(r, sub)
	h.signal()
	h.mu.Unlock()
	if done != nil {
		<-done
	}
	return nil
}

func (h *pluginHost) unbind(r *process, sub *subscription) (done <-chan struct{}) {
	if sub.stream == 0 && sub.pending == nil {
		return nil
	}
	result, old := sub.result, sub.stream
	// 先清除引用。释放最后一份使用权可能递归撤回依赖该结果的其他订阅。
	sub.pending, sub.result, sub.stream, sub.source = nil, nil, 0, ""
	if sub.personal {
		sub.language = h.personalLanguage
	}
	sub.revision = h.number()
	h.queue(r, delivery{msg: plugin.Message{Op: "end", ID: sub.port.ID, Stream: old}})
	if result != nil {
		return h.release(result)
	}
	return nil
}

func (h *pluginHost) attach(r *process, sub *subscription, result *localResult, source string) {
	if sub.personal {
		// 换来源时 unbind 可能已经读到新偏好，这次仍按实际翻成的语种。
		sub.language = result.stream.Language
	}
	sub.pending, sub.result, sub.stream, sub.source = nil, result, result.stream.ID, source
	sub.revision, sub.problem = h.number(), ""
	if sub.port.Scope == plugin.Local {
		for _, line := range result.stream.lines {
			h.deliver(r, sub, result.stream, line.Value)
		}
	}
	h.signal()
}
