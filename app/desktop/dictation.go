package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/transcribe"
)

// 语音输入：按住热键（或界面上的按钮）录音，松开后把整段录音交给 transcribe.WAV 识别，
// 文字按设置粘贴到当前窗口 / 复制到剪贴板 / 只记历史，每一段都记进历史（失败的也记，带原因）。
//
// 录音和识别分开：识别在一个后台协程里按先后顺序做，所以上一段还在识别时就可以按住说下一段，
// 结果按说话的先后送出。窗口关着也照样工作（这些都在 Go 核心里，和界面无关）。
//
// 验证：只用假录音 + 本地假的百炼服务（dictation_test.go）和隔离沙盒（私有 PipeWire、假 portal、假识别服务，
// app/shell/test）跑过；真麦克风、真识别模型、真桌面的 portal **都还没用过**。

// Recorder 录系统默认输入设备的 16 位单声道 PCM。onData 在音频线程里调用，必须立即返回。
// stop 停止录音并报告录音过程中设备有没有出问题。
type Recorder interface {
	Record(rate int, onData func([]byte)) (stop func() error, err error)
	Close()
}

// 录音来源。
const (
	SourceHotkey = "hotkey"
	SourceWindow = "window" // 界面上的按钮：这时焦点在 Vox 窗口自己身上，不自动粘贴
)

const (
	minRecording   = 300 * time.Millisecond // 短于它当误触，不识别
	maxRecording   = 5 * time.Minute        // 到点自动结束（热键卡住、忘了松开）；各家识别接口也只收几分钟
	transcribeWait = 2 * time.Minute        // 一段识别最多等多久
	silentPeak     = 64                     // 整段峰值低于它当没录到声音（麦克风静音、选错设备），不送去识别
	maxQueued      = 8                      // 最多积压几段等识别
)

// DictationStatus 是语音输入的实时状态，界面和托盘按它显示。
type DictationStatus struct {
	State   string           `json:"state"`            // idle / recording / transcribing
	Source  string           `json:"source,omitempty"` // 正在录的这段是热键还是界面按钮开始的
	Since   time.Time        `json:"since,omitempty"`  // 这段录音开始的时间
	Level   float64          `json:"level"`            // 最近的输入电平（0–1，峰值）
	Pending int              `json:"pending"`          // 还在识别或排队等识别的段数
	Last    *DictationResult `json:"last,omitempty"`   // 最近一段的结果
	Tooltip string           `json:"tooltip"`          // 托盘图标的提示文字
}

// DictationResult 是一段语音输入的结果。
type DictationResult struct {
	At      time.Time `json:"at"`
	OK      bool      `json:"ok"`
	Text    string    `json:"text,omitempty"`
	Message string    `json:"message"`           // 送到了哪里，或失败的原因
	Warning bool      `json:"warning,omitempty"` // 成功了但没完全按设置做到（比如只复制没粘贴）
	EntryID string    `json:"entryId,omitempty"` // 记进历史的那一条
}

type recording struct {
	source string
	start  time.Time
	model  dictModel
	set    Settings
	stop   func() error
	timer  *time.Timer
	done   chan struct{} // 关闭后电平协程退出

	mu    sync.Mutex
	pcm   bytes.Buffer
	peak  int // 整段峰值
	level int // 上次报电平之后的峰值
}

func (r *recording) write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	limit := int(maxRecording.Seconds()+5) * r.model.rate * 2
	if r.pcm.Len()+len(p) > limit { // 到上限后的数据不要了（计时器会结束这段）
		return
	}
	r.pcm.Write(p)
	for i := 0; i+1 < len(p); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(p[i:])))
		if v < 0 {
			v = -v
		}
		r.peak = max(r.peak, v)
		r.level = max(r.level, v)
	}
}

func (r *recording) takeLevel() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.level
	r.level = 0
	return float64(l) / 32768
}

type job struct {
	gen      uint64
	source   string
	model    dictModel
	set      Settings
	pcm      []byte
	duration time.Duration
	released time.Time
}

type dictation struct {
	mu        sync.Mutex
	rec       *recording
	level     float64
	pending   int
	last      *DictationResult
	gen       uint64             // Cancel 加一：排队中旧一代的段直接丢掉
	cancelJob context.CancelFunc // 正在识别的那段
	jobs      chan *job
}

// dictModel 是这次语音输入用的模型。
type dictModel struct {
	profile string
	label   string
	rate    int
}

// Dictation 返回语音输入的当前状态。
func (c *Core) Dictation() DictationStatus {
	d := &c.dict
	d.mu.Lock()
	defer d.mu.Unlock()
	st := DictationStatus{State: "idle", Pending: d.pending, Last: d.last}
	if d.pending > 0 {
		st.State = "transcribing"
	}
	if d.rec != nil {
		st.State, st.Source, st.Since, st.Level = "recording", d.rec.source, d.rec.start, d.level
	}
	switch {
	case st.State == "recording":
		st.Tooltip = "Vox：正在录音，松开热键结束"
	case st.State == "transcribing":
		st.Tooltip = "Vox：正在识别"
	case st.Last != nil && !st.Last.OK:
		st.Tooltip = "Vox：上一段失败：" + st.Last.Message
	case st.Last != nil:
		st.Tooltip = "Vox：" + st.Last.Message
	default:
		st.Tooltip = "Vox"
	}
	return st
}

func (c *Core) dictationChanged() { c.emit("dictation", c.Dictation()) }

// finish 记下一段的结果并通知界面；失败时窗口没开着就发桌面通知（不然关着窗口的用户什么也看不到）。
func (c *Core) finish(r DictationResult) {
	r.At = time.Now()
	c.dict.mu.Lock()
	c.dict.last = &r
	c.dict.mu.Unlock()
	c.dictationChanged()
	if (!r.OK || r.Warning) && !c.windowOpen.Load() {
		c.notify("Vox 语音输入", r.Message)
	}
}

func (c *Core) fail(err error) {
	c.finish(DictationResult{Message: err.Error()})
}

// pickModel 按设置找识别模型，检查它现在能不能用。
func (c *Core) pickModel(st Settings) (dictModel, error) {
	if st.Model == "" {
		return dictModel{}, errors.New("还没有选语音识别模型：请在「语音输入」里选一个")
	}
	if b := c.current(); b.state.Error != "" && len(b.chs) == 0 {
		return dictModel{}, errors.New("渠道配置读不出来，没法识别：" + b.state.Error)
	}
	for _, m := range c.transcribeModels() {
		if m.Profile != st.Model {
			continue
		}
		if m.Unavailable != "" {
			return dictModel{}, fmt.Errorf("识别模型 %s 现在用不了：%s", m.Label, m.Unavailable)
		}
		if !m.canLanguage(st.Language) {
			return dictModel{}, fmt.Errorf("识别模型 %s 不支持所选的语种 %q，请换一个语种或模型", m.Label, st.Language)
		}
		return dictModel{profile: m.Profile, label: m.Label, rate: m.Rate}, nil
	}
	return dictModel{}, fmt.Errorf("选的识别模型 %s 已经不在了（渠道或模型被删了），请重新选一个", st.Model)
}

// StartRecording 开始录一段。已经在录时：热键再按一次 = 结束这段（有的桌面只发「按下」不发「松开」，靠它兜底）。
func (c *Core) StartRecording(source string) error {
	d := &c.dict
	d.mu.Lock()
	if d.rec != nil {
		d.mu.Unlock()
		if source == SourceHotkey {
			c.StopRecording()
		}
		return nil
	}
	d.mu.Unlock()

	st, err := c.settings.get()
	if err != nil {
		c.fail(err)
		return err
	}
	m, err := c.pickModel(st)
	if err != nil {
		c.fail(err)
		return err
	}
	r := &recording{source: source, start: time.Now(), model: m, set: st, done: make(chan struct{})}
	d.mu.Lock()
	if d.rec != nil || c.closing.Load() { // 并发的另一次按下抢先了，或者正在退出
		d.mu.Unlock()
		return nil
	}
	d.rec = r // 先占住，录音设备打开期间的「松开」也能找到这段
	d.level = 0
	d.mu.Unlock()

	stop, err := c.recorder.Record(m.rate, r.write)
	if err != nil {
		d.mu.Lock()
		d.rec = nil
		d.mu.Unlock()
		close(r.done)
		c.fail(err)
		return err
	}
	r.mu.Lock()
	r.stop = stop
	r.mu.Unlock()
	d.mu.Lock()
	gone := d.rec != r
	d.mu.Unlock()
	if gone { // 设备打开得太慢，这期间已经松开 / 取消并放弃了这段：别把录音设备留开着
		_ = stop()
		return nil
	}
	r.timer = time.AfterFunc(maxRecording, func() { c.stopRecording(r) })
	c.dictationChanged()
	go c.watchLevel(r)
	return nil
}

func (c *Core) watchLevel(r *recording) {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-t.C:
			l := r.takeLevel()
			c.dict.mu.Lock()
			cur := c.dict.rec == r
			if cur {
				c.dict.level = l
			}
			c.dict.mu.Unlock()
			if cur {
				c.dictationChanged()
			}
		}
	}
}

// StopRecording 结束正在录的这段，交给后台识别。没在录时什么也不做。
func (c *Core) StopRecording() { c.stopRecording(nil) }

// detach 把正在录的那段（want 非空时必须是它）摘下来并停掉录音设备；返回 nil 表示没有。
func (c *Core) detach(want *recording) (*recording, error) {
	d := &c.dict
	d.mu.Lock()
	r := d.rec
	if r == nil || (want != nil && r != want) {
		d.mu.Unlock()
		return nil, nil
	}
	d.rec = nil
	d.mu.Unlock()
	close(r.done)
	if r.timer != nil {
		r.timer.Stop()
	}
	r.mu.Lock()
	stop := r.stop
	r.mu.Unlock()
	if stop == nil { // 设备还没打开好就松开了：等 StartRecording 打开后再停
		for i := 0; i < 100 && stop == nil; i++ {
			time.Sleep(20 * time.Millisecond)
			r.mu.Lock()
			stop = r.stop
			r.mu.Unlock()
		}
		if stop == nil {
			return r, errors.New("录音设备打开太慢")
		}
	}
	return r, stop()
}

func (c *Core) stopRecording(want *recording) {
	r, err := c.detach(want)
	if r == nil {
		return
	}
	dur := time.Since(r.start)
	r.mu.Lock()
	pcm, peak := r.pcm.Bytes(), r.peak
	r.mu.Unlock()
	switch {
	case err != nil:
		c.fail(fmt.Errorf("录音中断：%v", err))
		return
	case dur < minRecording:
		c.finish(DictationResult{OK: true, Message: "按得太短（不到 0.3 秒），当作误触，没有识别"})
		return
	case len(pcm) == 0:
		c.fail(errors.New("没有收到任何录音数据：请检查系统的默认输入设备"))
		return
	case peak < silentPeak:
		c.fail(errors.New("没有录到声音：麦克风可能静音了，或者系统默认输入设备不对"))
		return
	}
	d := &c.dict
	d.mu.Lock()
	j := &job{gen: d.gen, source: r.source, model: r.model, set: r.set, pcm: pcm, duration: dur, released: time.Now()}
	if d.pending >= maxQueued {
		d.mu.Unlock()
		c.fail(errors.New("前面还有好几段在识别，这段没有排上，请稍后再说"))
		return
	}
	d.pending++
	d.mu.Unlock()
	c.dictationChanged()
	d.jobs <- j // 通道容量 = maxQueued，不会卡住
}

// CancelDictation 丢掉正在录的这段，并取消正在识别和排队中的段。
func (c *Core) CancelDictation() {
	d := &c.dict
	d.mu.Lock()
	d.gen++
	cancel := d.cancelJob
	d.mu.Unlock()
	r, _ := c.detach(nil)
	if cancel != nil {
		cancel()
	}
	if r != nil || cancel != nil {
		c.finish(DictationResult{OK: true, Message: "已取消"})
	}
}

// worker 按顺序识别、送出、记历史。
func (c *Core) worker() {
	defer close(c.workerDone)
	for j := range c.dict.jobs {
		c.process(j)
		c.dict.mu.Lock()
		c.dict.pending--
		c.dict.mu.Unlock()
		c.dictationChanged()
	}
}

func (c *Core) process(j *job) {
	d := &c.dict
	ctx, cancel := context.WithTimeout(c.ctx, transcribeWait)
	defer cancel()
	d.mu.Lock()
	if j.gen != d.gen {
		d.mu.Unlock()
		return // 排队时被取消了（CancelDictation 已经报过「已取消」）
	}
	d.cancelJob = cancel
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.cancelJob = nil
		d.mu.Unlock()
	}()

	res, err := transcribe.WAV(ctx, c.currentTenant(), j.model.profile, wavFile(j.pcm, j.model.rate), transcribe.Options{Language: j.set.Language})
	entry := HistoryEntry{Time: j.released.Add(-j.duration), DurationMs: j.duration.Milliseconds(), LatencyMs: time.Since(j.released).Milliseconds(), Model: j.model.label}
	if err != nil {
		if errors.Is(err, context.Canceled) && c.ctx.Err() == nil {
			return // 用户取消（已经报过）；退出时的取消也不记
		}
		if c.ctx.Err() != nil {
			return
		}
		entry.Error = explainTranscribeError(err)
		e, herr := c.history.Append(entry)
		msg := "识别失败：" + entry.Error
		if herr != nil {
			msg += "（也没能记进历史：" + herr.Error() + "）"
		}
		c.finish(DictationResult{Message: msg, EntryID: e.ID})
		c.emit("history", nil)
		return
	}
	text := CleanText(res.Text, j.set.StripPunctuation, j.set.SentenceBreak)
	if strings.TrimSpace(text) == "" {
		c.finish(DictationResult{OK: true, Warning: true, Message: "没有识别出文字（录音里可能没人说话）"})
		return
	}
	entry.Text = text
	mode := j.set.Output
	note := ""
	if mode == OutputPaste && j.source == SourceWindow {
		mode, note = OutputClipboard, "（从 Vox 窗口里开始的录音不自动粘贴，免得粘进 Vox 自己）"
	}
	del, derr := c.output.Deliver(ctx, text, mode)
	r := DictationResult{OK: true, Text: text, Message: del.Summary + note, Warning: del.Warning}
	if derr != nil {
		r.Warning, r.Message = true, "识别出来了，但没能送出："+derr.Error()+"。文字在历史里，可以从那里复制"
		entry.Delivery = "没送出：" + derr.Error()
	} else {
		entry.Delivery = del.Summary
	}
	e, herr := c.history.Append(entry)
	r.EntryID = e.ID
	if herr != nil {
		r.Warning = true
		r.Message += "；没能记进历史：" + herr.Error()
	}
	c.finish(r)
	c.emit("history", nil)
}

// explainTranscribeError 把识别错误换成用户能照着处理的话。
func explainTranscribeError(err error) string {
	var ue *contract.UpstreamError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "等了 2 分钟没有结果，请检查网络，或换一个模型"
	case errors.Is(err, engine.ErrUnknownProfile):
		return "模型已经不可用（渠道配置改过了），请重新选择"
	case errors.As(err, &ue):
		detail := strings.TrimSpace(ue.Code + " " + ue.Message)
		switch ue.Class {
		case contract.UpstreamAuth:
			return "服务商不认这把密钥，请在「模型」里换一把（" + detail + "）"
		case contract.UpstreamPermission:
			return "账号没有权限或欠费，请到服务商控制台处理（" + detail + "）"
		case contract.UpstreamNotFound:
			return "服务商那里没有这个模型，请检查模型名（" + detail + "）"
		case contract.UpstreamRateLimit:
			return "被服务商限流或额度用完，稍后再试（" + detail + "）"
		case contract.UpstreamBadRequest:
			return "服务商不接受这次请求（" + detail + "）"
		}
		return "服务商出错：" + ue.Error()
	case errors.As(err, &netErr):
		return "连不上识别服务（检查网络和渠道地址）：" + err.Error()
	}
	return err.Error()
}

// wavFile 给 16 位单声道 PCM 加 WAV 头。
func wavFile(pcm []byte, rate int) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}
