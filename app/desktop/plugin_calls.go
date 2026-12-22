package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/w23x0/Vox/app/plugin"
)

// 插件用 call 直接调用宿主提供的功能，宿主回 result。启用插件就表示信任它，不再逐项授权。
// 这里不认识 dictate 或任何具体插件。
func (h *pluginHost) runCall(r *process, m plugin.Message) {
	value, err := h.callHost(r, m.Method, m.ID, m.Value)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reply(r, m.Call, value, err)
}

// reply 调用方持有 h.mu。
func (h *pluginHost) reply(r *process, call uint64, value any, err error) {
	msg := plugin.Message{Op: "result", Call: call}
	if err == nil {
		msg.Value, err = json.Marshal(value)
	}
	if err != nil {
		msg.Value, msg.Error = nil, explainModelError(err)
	}
	if r.p.run == r && r.ctx.Err() == nil {
		h.queue(r, delivery{msg: msg})
	}
}

// callHost 处理一次调用。id 只有 model.* 用，是插件给那次模型调用起的编号。
func (h *pluginHost) callHost(r *process, method, id string, params json.RawMessage) (any, error) {
	if h.core == nil {
		return nil, errors.New("宿主没有提供系统能力")
	}
	switch method {
	case "model.list":
		return h.core.current().models, nil
	case "model.open":
		return h.openModel(r, id, params)
	case "model.cancel":
		h.mu.Lock()
		m := r.models[id]
		h.mu.Unlock()
		if m == nil {
			return nil, errModelGone
		}
		m.sess.Cancel()
		return nil, nil
	case "output.copy":
		return h.deliverOutput(r.ctx, params, OutputClipboard)
	case "output.paste":
		return h.deliverOutput(r.ctx, params, OutputPaste)
	case "microphone.list":
		return h.core.Microphones(), nil
	case "microphone.start":
		return h.startMicrophone(r, params)
	case "microphone.stop":
		drained, err := h.stopMicrophone(r)
		<-drained
		return nil, err
	case "hotkey.status":
		return h.pluginHotkeyStatus(r, params)
	case "hotkey.subscribe":
		var p struct {
			Action      string `json:"action"`
			Description string `json:"description"`
		}
		if json.Unmarshal(params, &p) != nil || p.Action == "" {
			return nil, errors.New("hotkey.subscribe 需要 action 和 description")
		}
		internal, err := h.core.hk.register(r.p.manifest.ID, p.Action, p.Description)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.p.run != r || r.ctx.Err() != nil {
			return nil, errors.New("插件没有在运行")
		}
		if old := h.hotkeySubs[internal]; old.proc != nil && old.proc != r {
			return nil, errors.New("热键动作已经被占用")
		}
		for key, sub := range h.hotkeySubs {
			if sub.proc == r && key != internal {
				return nil, errors.New("一个插件进程只能订阅一个热键动作")
			}
		}
		h.hotkeySubs[internal] = hotkeySub{proc: r, action: p.Action}
		return h.core.hk.status(internal), nil
	case "hotkey.enable":
		var p struct {
			Action  string `json:"action"`
			Enabled *bool  `json:"enabled"`
		}
		if json.Unmarshal(params, &p) != nil || p.Action == "" || p.Enabled == nil {
			return nil, errors.New("hotkey.enable 需要 action 和 enabled")
		}
		internal, err := h.hotkeyInternal(r, p.Action)
		if err != nil {
			return nil, err
		}
		state, err := h.core.hk.enable(internal, *p.Enabled)
		if err != nil {
			return nil, err
		}
		return state, nil
	case "hotkey.configure":
		var p struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(params, &p) != nil || p.Action == "" {
			return nil, errors.New("hotkey.configure 需要 action")
		}
		internal, err := h.hotkeyInternal(r, p.Action)
		if err != nil {
			return nil, err
		}
		return nil, h.core.hk.configure(internal)
	case "notify.show":
		var p struct {
			Summary string `json:"summary"`
			Body    string `json:"body"`
		}
		if json.Unmarshal(params, &p) != nil || p.Summary == "" && p.Body == "" {
			return nil, errors.New("通知需要 summary 或 body")
		}
		if h.core.notify == nil {
			return nil, errors.New("当前宿主没有通知")
		}
		// 窗口开着时页面自己会显示失败原因，不重复弹桌面通知。
		if h.core.windowOpen.Load() {
			return nil, nil
		}
		h.core.notify(p.Summary, p.Body)
		return nil, nil
	}
	return nil, fmt.Errorf("没有 %q 这个方法", method)
}

func (h *pluginHost) deliverOutput(parent context.Context, params json.RawMessage, mode string) (any, error) {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Text == "" {
		return nil, errors.New("输出文字不能为空")
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	del, err := h.core.output.Deliver(ctx, p.Text, mode)
	if err != nil {
		return nil, err
	}
	return map[string]any{"summary": del.Summary, "warning": del.Warning}, nil
}

// stopMicrophone 先停录音，再让转发协程把已经录到的声音送完。drained 关闭时，
// 最后一段已排进插件的发送队列，之后回的 result 一定排在它后面。
// 持有 h.mu 时不能等 drained：转发协程也要用这把锁。
func (h *pluginHost) stopMicrophone(r *process) (drained <-chan struct{}, err error) {
	r.micMu.Lock()
	stop, done, sent := r.micStop, r.micDone, r.micDrained
	r.micStop, r.micDone, r.micDrained = nil, nil, nil
	r.micMu.Unlock()
	if stop == nil {
		none := make(chan struct{})
		close(none)
		return none, nil
	}
	err = stop()
	close(done)
	return sent, err
}

func (h *pluginHost) startMicrophone(r *process, params json.RawMessage) (any, error) {
	var p struct {
		Device string `json:"device"`
		Rate   int    `json:"rate"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Rate < 8000 || p.Rate > 192000 {
		return nil, errors.New("麦克风需要 device 和 8000 到 192000 之间的 rate")
	}
	if h.core.recorder == nil {
		return nil, errors.New("宿主没有录音设备")
	}
	old, _ := h.stopMicrophone(r)
	<-old
	done, drained := make(chan struct{}), make(chan struct{})
	frames := make(chan []byte, 64)
	stop, err := h.core.recorder.Record(p.Device, p.Rate, func(pcm []byte) {
		if len(pcm) == 0 {
			return
		}
		b := append([]byte(nil), pcm...)
		select {
		case frames <- b:
		default: // 插件来不及收或宿主正忙时丢帧，不让音频回调阻塞
		}
	})
	if err != nil {
		return nil, err
	}
	r.micMu.Lock()
	r.micStop, r.micDone, r.micDrained = stop, done, drained
	r.micMu.Unlock()
	push := func(pcm []byte) {
		raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(pcm))
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.p.run == r && r.ctx.Err() == nil {
			h.queue(r, delivery{msg: plugin.Message{Op: "audio", ID: "microphone", Value: raw}})
		}
	}
	h.workers.Go(func() {
		defer close(drained)
		for {
			select {
			case <-r.ctx.Done():
				return
			case pcm := <-frames:
				push(pcm)
			case <-done:
				// 录音已停，不会再有新的，送完剩下的就结束。
				for {
					select {
					case pcm := <-frames:
						push(pcm)
					default:
						return
					}
				}
			}
		}
	})
	return map[string]any{"stream": "microphone", "rate": p.Rate}, nil
}

// sendHotkey 按内部动作 ID 把按键事件转给订阅它的插件进程。
func (h *pluginHost) sendHotkey(internal string, pressed bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub, ok := h.hotkeySubs[internal]
	if !ok || sub.proc == nil || sub.proc.p.run != sub.proc || sub.proc.ctx.Err() != nil {
		return false
	}
	h.queue(sub.proc, delivery{msg: plugin.Message{Op: "hotkey", ID: sub.action, Pressed: pressed}})
	return true
}

func (h *pluginHost) hotkeyInternal(r *process, action string) (string, error) {
	if r == nil || r.p == nil {
		return "", errors.New("插件没有在运行")
	}
	internal := r.p.manifest.ID + "/" + action
	h.mu.Lock()
	defer h.mu.Unlock()
	sub, ok := h.hotkeySubs[internal]
	if !ok || sub.proc != r || sub.action != action {
		return "", errors.New("请先订阅热键")
	}
	return internal, nil
}

func (h *pluginHost) pluginHotkeyStatus(r *process, params json.RawMessage) (HotkeyState, error) {
	var p struct {
		Action string `json:"action"`
	}
	if decode(params, &p) != nil {
		return HotkeyState{}, errors.New("hotkey.status 参数不对")
	}
	internal, err := h.hotkeyInternal(r, p.Action)
	if err != nil {
		return HotkeyState{}, err
	}
	return h.core.hk.status(internal), nil
}
