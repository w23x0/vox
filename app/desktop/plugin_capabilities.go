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
	if r.p == nil || !slices.Contains(r.p.manifest.Capabilities, ns) {
		return nil, fmt.Errorf("插件没有声明 %q 能力", ns)
	}
	if !slices.Contains(r.p.config.Capabilities, ns) {
		return nil, fmt.Errorf("用户还没有授权插件使用 %q 能力", ns)
	}
	if h.core == nil {
		return nil, errors.New("宿主没有提供系统能力")
	}
	switch method {
	case "models.transcribe.list":
		return h.core.transcribeModels(), nil
	case "models.transcribe":
		return h.transcribe(r.ctx, params)
	case "models.transcribe.start":
		return h.startLive(r, params)
	case "models.transcribe.write":
		return nil, h.writeLive(r, params)
	case "models.transcribe.finish":
		return h.finishLive(r, params)
	case "models.transcribe.cancel":
		return nil, h.cancelLive(r, params)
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

type liveSession struct {
	id     string
	live   *transcribe.Live
	cancel context.CancelFunc
}

// startLive 给插件开一次边说边出字的会话。宿主把模型预览用 transcript 消息推回插件，
// 插件随录随写 PCM，说完了调用 models.transcribe.finish 拿定稿。
func (h *pluginHost) startLive(r *process, params json.RawMessage) (any, error) {
	var p struct {
		Profile  string `json:"profile"`
		Language string `json:"language"`
		Rate     int    `json:"rate"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Profile == "" || p.Rate < 8000 || p.Rate > 192000 {
		return nil, errors.New("实时识别需要 profile 和 8000 到 192000 之间的 rate")
	}
	if h.core == nil {
		return nil, errors.New("宿主没有提供识别模型")
	}
	r.liveMu.Lock()
	if r.lives == nil {
		r.lives = map[string]*liveSession{}
	}
	r.liveNext++
	id := fmt.Sprintf("transcribe-%d", r.liveNext)
	r.liveMu.Unlock()
	ctx, cancel := context.WithCancel(r.ctx)
	live, err := transcribe.Stream(ctx, h.core.currentTenant(), p.Profile, transcribe.StreamOptions{
		Language: p.Language,
		OnPartial: func(pt transcribe.Partial) {
			raw, _ := json.Marshal(map[string]string{"text": pt.Text, "final": pt.Final})
			h.mu.Lock()
			if r.p.run == r && r.ctx.Err() == nil {
				h.queue(r, delivery{msg: plugin.Message{Op: "transcript", ID: id, Value: raw}})
			}
			h.mu.Unlock()
		},
	})
	if err != nil {
		cancel()
		return nil, errors.New(explainTranscribeError(err))
	}
	if live.Rate() != p.Rate {
		cancel()
		live.Cancel()
		return nil, fmt.Errorf("实时识别模型需要 %d Hz 录音，插件请求的是 %d Hz", live.Rate(), p.Rate)
	}
	r.liveMu.Lock()
	if r.p.run != r || r.ctx.Err() != nil {
		r.liveMu.Unlock()
		cancel()
		live.Cancel()
		return nil, errors.New("插件没有在运行")
	}
	r.lives[id] = &liveSession{id: id, live: live, cancel: cancel}
	r.liveMu.Unlock()
	return map[string]any{"id": id, "rate": live.Rate()}, nil
}

func (h *pluginHost) writeLive(r *process, params json.RawMessage) error {
	var p struct {
		ID  string `json:"id"`
		PCM []byte `json:"pcm"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.ID == "" || len(p.PCM) == 0 {
		return errors.New("实时识别写入需要 id 和 pcm")
	}
	r.liveMu.Lock()
	s := r.lives[p.ID]
	r.liveMu.Unlock()
	if s == nil {
		return errors.New("实时识别会话不存在")
	}
	s.live.Write(p.PCM)
	return nil
}

func (h *pluginHost) finishLive(r *process, params json.RawMessage) (any, error) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.ID == "" {
		return nil, errors.New("实时识别结束需要 id")
	}
	r.liveMu.Lock()
	s := r.lives[p.ID]
	delete(r.lives, p.ID)
	r.liveMu.Unlock()
	if s == nil {
		return nil, errors.New("实时识别会话不存在")
	}
	defer s.cancel()
	s.live.Close()
	ctx, cancel := context.WithTimeout(r.ctx, 2*time.Minute)
	defer cancel()
	res, err := s.live.Wait(ctx)
	if err != nil {
		return nil, errors.New(explainTranscribeError(err))
	}
	return map[string]string{"text": res.Text}, nil
}

func (h *pluginHost) cancelLive(r *process, params json.RawMessage) error {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.ID == "" {
		return errors.New("取消实时识别需要 id")
	}
	r.liveMu.Lock()
	s := r.lives[p.ID]
	delete(r.lives, p.ID)
	r.liveMu.Unlock()
	if s != nil {
		s.live.Cancel()
		s.cancel()
	}
	return nil
}

func (h *pluginHost) stopLives(r *process) {
	r.liveMu.Lock()
	lives := r.lives
	r.lives = nil
	r.liveMu.Unlock()
	for _, s := range lives {
		s.live.Cancel()
		s.cancel()
	}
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

type pluginHotkeyStatus struct {
	Hotkey HotkeyState `json:"hotkey"`
	Mode   string      `json:"mode"`
}

func (h *pluginHost) pluginHotkeyStatus(r *process, params json.RawMessage) (pluginHotkeyStatus, error) {
	var p struct {
		Action string `json:"action"`
	}
	if len(params) > 0 && string(params) != "null" {
		if json.Unmarshal(params, &p) != nil {
			return pluginHotkeyStatus{}, errors.New("hotkey.status 参数不对")
		}
	}
	internal, err := h.hotkeyInternal(r, p.Action)
	if err != nil {
		return pluginHotkeyStatus{}, err
	}
	mode := ""
	if r.p != nil {
		mode = r.p.config.Values["hotkeyMode"]
	}
	if mode == "" {
		mode = HotkeyHold
	}
	return pluginHotkeyStatus{Hotkey: h.core.hk.status(internal), Mode: mode}, nil
}
