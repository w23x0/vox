package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/transcribe"
)

// 插件通过 call / result 使用宿主明确声明的通用系统能力。
// 这里的能力不认识 dictate 或任何具体插件；插件必须在清单里声明才能调用。
func (h *pluginHost) runCapability(r *process, call uint64, method string, params json.RawMessage) {
	value, err := h.callCapability(r, method, params)
	var raw json.RawMessage
	if err == nil {
		raw, err = json.Marshal(value)
	}
	msg := plugin.Message{Op: "result", Call: call}
	if err != nil {
		msg.Error = err.Error()
	} else {
		msg.Value = raw
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.p.run == r && r.ctx.Err() == nil {
		h.queue(r, delivery{msg: msg})
	}
}

func (h *pluginHost) callCapability(r *process, method string, params json.RawMessage) (any, error) {
	ns, _, ok := strings.Cut(method, ".")
	if !ok || !plugin.KnownCapability(ns) {
		return nil, errors.New("未知的宿主能力")
	}
	if !slices.Contains(r.p.manifest.Capabilities, ns) {
		return nil, fmt.Errorf("插件没有声明 %q 能力", ns)
	}
	if h.core == nil {
		return nil, errors.New("宿主没有提供系统能力")
	}
	switch method {
	case "models.transcribe.list":
		return h.core.transcribeModels(), nil
	case "models.transcribe":
		return h.transcribe(r.ctx, params)
	case "output.copy":
		return h.deliverOutput(r.ctx, params, OutputClipboard)
	case "output.paste":
		return h.deliverOutput(r.ctx, params, OutputPaste)
	case "microphone.list":
		return h.core.Microphones(), nil
	case "microphone.start":
		return h.startMicrophone(r, params)
	case "microphone.stop":
		if err := h.stopMicrophone(r); err != nil {
			return nil, err
		}
		return nil, nil
	case "hotkey.status":
		return h.pluginHotkeyStatus(r)
	case "hotkey.subscribe":
		h.mu.Lock()
		if r.p.run != r || r.ctx.Err() != nil {
			h.mu.Unlock()
			return nil, errors.New("插件没有在运行")
		}
		h.hotkeyProc = r
		h.mu.Unlock()
		return nil, nil
	case "hotkey.enable":
		var p struct {
			Enabled *bool `json:"enabled"`
		}
		if json.Unmarshal(params, &p) != nil || p.Enabled == nil {
			return nil, errors.New("hotkey.enable 需要 enabled")
		}
		state, err := h.core.hk.enable(*p.Enabled)
		if err != nil {
			return nil, err
		}
		return state, nil
	case "hotkey.configure":
		return nil, h.core.hk.configure()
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
	return nil, errors.New("能力方法不存在")
}

func (h *pluginHost) transcribe(parent context.Context, params json.RawMessage) (any, error) {
	var p struct {
		Profile  string `json:"profile"`
		Language string `json:"language"`
		Rate     int    `json:"rate"`
		PCM      []byte `json:"pcm"` // JSON base64，单声道 16 位小端
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Profile == "" || len(p.PCM) == 0 || p.Rate < 8000 || p.Rate > 192000 {
		return nil, errors.New("整段识别需要 profile、rate、pcm")
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	res, err := transcribe.WAV(ctx, h.core.currentTenant(), p.Profile, wavFile(p.PCM, p.Rate), transcribe.Options{Language: p.Language})
	if err != nil {
		return nil, errors.New(explainTranscribeError(err))
	}
	return map[string]string{"text": res.Text}, nil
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

func (h *pluginHost) stopMicrophone(r *process) error {
	r.micMu.Lock()
	stop, done := r.micStop, r.micDone
	r.micStop, r.micDone = nil, nil
	r.micMu.Unlock()
	if done != nil {
		close(done)
	}
	if stop == nil {
		return nil
	}
	return stop()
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
	_ = h.stopMicrophone(r)
	done := make(chan struct{})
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
	r.micStop, r.micDone = stop, done
	r.micMu.Unlock()
	h.workers.Go(func() {
		for {
			select {
			case <-done:
				return
			case <-r.ctx.Done():
				return
			case pcm := <-frames:
				raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(pcm))
				h.mu.Lock()
				if r.p.run == r && r.ctx.Err() == nil {
					h.queue(r, delivery{msg: plugin.Message{Op: "audio", ID: "microphone", Value: raw}})
				}
				h.mu.Unlock()
			}
		}
	})
	return map[string]any{"stream": "microphone", "rate": p.Rate}, nil
}

func (h *pluginHost) sendHotkey(pressed bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.hotkeyProc
	if r == nil || r.p.run != r || r.ctx.Err() != nil {
		return false
	}
	h.queue(r, delivery{msg: plugin.Message{Op: "hotkey", ID: "dictate", Pressed: pressed}})
	return true
}

type pluginHotkeyStatus struct {
	Hotkey HotkeyState `json:"hotkey"`
	Mode   string      `json:"mode"`
}

func (h *pluginHost) pluginHotkeyStatus(r *process) (pluginHotkeyStatus, error) {
	mode := ""
	if r != nil && r.p != nil {
		mode = r.p.config.Values["hotkeyMode"]
	}
	if mode == "" {
		if h.core.settings != nil {
			st, err := h.core.settings.get()
			if err != nil {
				return pluginHotkeyStatus{}, err
			}
			mode = st.HotkeyMode
		}
		if mode == "" {
			mode = HotkeyHold
		}
	}
	return pluginHotkeyStatus{Hotkey: h.core.hk.status(), Mode: mode}, nil
}
