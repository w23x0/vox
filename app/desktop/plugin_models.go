package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// 插件按模型名直接调用模型：model.open 开一次调用，model.send 送帧，model.end 说送完了，
// 模型的输出用 model 消息推回，最后一定有一条 modelEnd。文本、识别、翻译走的都是这一套，
// 宿主只负责按名字找到渠道、带上密钥，不解释内容。插件看不到渠道和密钥。

const (
	maxModelCalls = 16   // 一个插件同时进行的调用
	modelBacklog  = 64   // 一次调用里还没处理的 send / end
	modelOutput   = 1024 // 模型输出等插件读走的帧数
)

// modelCall 是插件的一次模型调用。编号由插件起，输出不会早于插件知道编号。
type modelCall struct {
	id    string
	sess  *engine.Session
	input chan modelInput
}

type modelInput struct {
	call  uint64
	value json.RawMessage // 空 = 送完了
}

func (c *Core) modelProfile(model string) (string, error) {
	b := c.current()
	if b.state.Error != "" && len(b.entries) == 0 {
		return "", errors.New(b.state.Error)
	}
	e, err := channel.Pick(b.entries, model)
	return e.Profile, err
}

func (h *pluginHost) openModel(r *process, id string, params json.RawMessage) (any, error) {
	var p struct {
		Model  string          `json:"model"`
		Mode   contract.Mode   `json:"mode"`
		Params json.RawMessage `json:"params"`
	}
	if err := decode(params, &p); err != nil || p.Model == "" || p.Mode == 0 {
		return nil, errors.New("model.open 需要 model 和 mode（unary、stream 或 duplex），可带 params")
	}
	if !plugin.ID(id) {
		return nil, errors.New("model.open 需要插件给这次调用起一个 id")
	}
	profile, err := h.core.modelProfile(p.Model)
	if err != nil {
		return nil, err
	}
	// 插件自己决定送多快，跟不上时让它等，不丢声音。
	sess, err := h.core.currentTenant().Open(r.ctx, engine.OpenOptions{Profile: profile, Mode: p.Mode, Params: p.Params,
		Caller: "plugin:" + r.p.manifest.ID, ReliableAudio: true})
	if err != nil {
		return nil, err
	}
	var spec *contract.Spec
	if s, ok := sess.Spec(); ok {
		if !slices.Contains(s.Modes, p.Mode) {
			sess.Cancel()
			return nil, fmt.Errorf("模型 %s 不支持 %s 调用", p.Model, p.Mode)
		}
		spec = &s
	}
	m := &modelCall{id: id, sess: sess, input: make(chan modelInput, modelBacklog)}
	h.mu.Lock()
	switch {
	case r.p.run != r || r.ctx.Err() != nil:
		err = errors.New("插件没有在运行")
	case r.models[id] != nil:
		err = fmt.Errorf("调用 %s 还没结束，请换一个 id", id)
	case len(r.models) >= maxModelCalls:
		err = fmt.Errorf("同时进行的模型调用太多，最多 %d 个", maxModelCalls)
	default:
		if r.models == nil {
			r.models = map[string]*modelCall{}
		}
		r.models[id] = m
	}
	h.mu.Unlock()
	if err != nil {
		sess.Cancel()
		return nil, err
	}
	sub := sess.Subscribe(queue.Reliable, modelOutput)
	sess.Start()
	h.workers.Go(func() { h.feedModel(r, m, spec) })
	h.workers.Go(func() { h.drainModel(r, m, sub) })
	return map[string]any{"spec": spec}, nil
}

// sendModel 按到达顺序排队，调用方持有 h.mu。每一条处理完才回 result，插件据此控制速度。
func (h *pluginHost) sendModel(r *process, id string, in modelInput) {
	m := r.models[id]
	if m == nil {
		h.reply(r, in.call, nil, errModelGone)
		return
	}
	select {
	case m.input <- in:
	default:
		h.reply(r, in.call, nil, errors.New("送得太快，请等前面的 result 回来再送"))
	}
}

var errModelGone = errors.New("这次模型调用不存在或已经结束")

func (h *pluginHost) feedModel(r *process, m *modelCall, spec *contract.Spec) {
	var seq [contract.KindControl + 1]uint64
	var samples int64
	put := func(raw json.RawMessage) error {
		var j gateway.JSONFrame
		if err := decode(raw, &j); err != nil {
			return errors.New("model.send 的内容不是有效的帧")
		}
		f, err := j.Frame()
		if err != nil {
			return errors.New("model.send 的 kind 只能是 audio、text、image 或 control")
		}
		seq[f.Kind]++
		f.Seq = seq[f.Kind]
		if f.Kind == contract.KindAudio && spec != nil {
			if spec.AudioIn == nil {
				return errors.New("这个模型不收声音")
			}
			if f.Codec == "" {
				f.Codec = spec.AudioIn.Codec
			}
			if f.Codec != spec.AudioIn.Codec {
				return fmt.Errorf("这个模型要的声音格式是 %s", spec.AudioIn.Codec)
			}
			if f.Codec == contract.CodecPCM16 && spec.AudioIn.Rate > 0 {
				f.TS = samples * 1_000_000 / int64(spec.AudioIn.Rate)
				samples += int64(len(f.Data) / 2 / max(spec.AudioIn.Channels, 1))
			}
		}
		if err := m.sess.Send(m.sess.Context(), f); err != nil {
			return errModelGone
		}
		return nil
	}
	answer := func(in modelInput, err error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.reply(r, in.call, nil, err)
	}
	for {
		select {
		case in := <-m.input:
			if len(in.value) == 0 {
				m.sess.CloseInput()
				answer(in, nil)
			} else {
				answer(in, put(in.value))
			}
		case <-m.sess.Done():
			// 先摘掉，之后不会再有新的排进来，再答复剩下的。
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(r.models, m.id)
			for {
				select {
				case in := <-m.input:
					h.reply(r, in.call, nil, errModelGone)
				default:
					return
				}
			}
		}
	}
}

func (h *pluginHost) drainModel(r *process, m *modelCall, sub *hub.Subscription) {
	var failed error
	for f := range sub.C() {
		if f.IsControl(contract.CtlError) || failed != nil {
			continue // 结束原因统一由 modelEnd 给出
		}
		raw, err := json.Marshal(gateway.ToJSON(f))
		if err != nil || len(raw) > plugin.MaxLine-256 {
			failed = errors.New("模型返回的单条内容太大，插件接口传不了")
			m.sess.Cancel()
			continue
		}
		h.push(r, plugin.Message{Op: "model", ID: m.id, Value: raw})
	}
	<-m.sess.Done()
	err := m.sess.Err()
	switch {
	case failed != nil:
		err = failed
	case errors.Is(sub.Err(), hub.ErrSlowConsumer):
		m.sess.Cancel()
		err = errors.New("插件来不及读模型的输出，这次调用已中断")
	}
	end := plugin.Message{Op: "modelEnd", ID: m.id}
	if err != nil {
		end.Error, end.Code = explainModelError(err), modelErrorCode(err)
	}
	h.push(r, end)
}

func modelErrorCode(err error) string {
	var ue *contract.UpstreamError
	switch {
	case errors.As(err, &ue):
		return ue.Class.String()
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return ""
}

// push 等这一条真的写给插件才返回，所以模型输出再快也只占发送队列的一格，不会把插件当成卡死断开。
func (h *pluginHost) push(r *process, msg plugin.Message) {
	sent := make(chan struct{})
	h.mu.Lock()
	h.queue(r, delivery{msg: msg, sent: sent})
	h.mu.Unlock()
	select {
	case <-sent:
	case <-r.ctx.Done():
	}
}
