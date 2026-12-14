package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/transcribe"
)

// 语音输入：按住热键（或界面上的按钮）录音，松开后把整段录音交给 transcribe.WAV 识别，
// 文字按设置粘贴到当前窗口 / 复制到剪贴板 / 只记历史，每一段都记进历史（失败的也记，带原因）。
//
// 边说边出字（Settings.Streaming，模型声明了 Duplex 识别时才用）：排除误触、收到声音后开实时识别会话（transcribe.Stream），
// 录音随录随送，界面和托盘提示里显示预览（DictationStatus.Preview）。预览只给人看，从不粘贴；松开后等实时会话定稿，
// 送出的只有定稿全文，所以不会把预览和结果各送一遍。实时会话出错、丢帧时，用留着的整段录音改走整段识别（transcribe.WAV），
// 结果里注明；服务商明确拒绝（密钥、权限、额度、参数）时不再重试，直接报。取消、退出、误触时实时会话立刻关掉。
//
// 整段识别前按设置整理录音（audioproc.go：自动调音量、裁首尾静音）；实时识别送原始录音，保留的也是原始录音。
// 一段录音到了时长上限（Settings.MaxSeconds）自动结束；打开「说完自动结束」（Settings.SilenceStopMs）时，开口说过话之后
// 连续静音够久也自动结束。自动结束和手动结束、取消、热键同时发生时，detach 保证只有一个摘下这段。
//
// 录音和识别分开：识别在一个后台协程里按先后顺序做，所以上一段还在识别时就可以按住说下一段，
// 结果按说话的先后送出。窗口关着也照样工作（这些都在 Go 核心里，和界面无关）。
//
// 验证：只用假录音 + 本地假的百炼服务（dictation_test.go）和隔离沙盒（私有 PipeWire、假 portal、假识别服务，
// app/shell/test）跑过；真麦克风、真识别模型、真桌面的 portal **都还没用过**。

// Recorder 录输入设备的 16 位单声道 PCM。device 是 audio.Device.ID，空 = 系统默认输入设备。
// onData 在音频线程里调用，必须立即返回。stop 停止录音并报告录音过程中设备有没有出问题。
type Recorder interface {
	Record(device string, rate int, onData func([]byte)) (stop func() error, err error)
	Microphones() ([]audio.Device, error)
	Close()
}

// ErrMicrophoneGone：设置里选的麦克风现在不在了。不悄悄换成系统默认设备，让用户自己选。
var ErrMicrophoneGone = errors.New("选的麦克风现在不在（拔掉了或改了名）：请在「语音输入」里换一个，或改回「系统默认」")

// 录音来源。
const (
	SourceHotkey = "hotkey"
	SourceWindow = "window" // 界面上的按钮：这时焦点在 Vox 窗口自己身上，不自动粘贴
	SourceTray   = "tray"   // 托盘菜单：焦点还在用户原来的窗口上，照设置粘贴
)

// Microphones 是界面上选麦克风用的设备列表。
type Microphones struct {
	List  []audio.Device `json:"list"`
	Error string         `json:"error,omitempty"` // 列不出来的原因（音频服务没连上等）
}

// Microphones 列出现在能用的输入设备。
func (c *Core) Microphones() Microphones {
	list, err := c.recorder.Microphones()
	m := Microphones{List: list}
	if m.List == nil {
		m.List = []audio.Device{}
	}
	if err != nil {
		m.Error = err.Error()
	}
	return m
}

const (
	minRecording   = 300 * time.Millisecond // 短于它当误触，不识别
	transcribeWait = 2 * time.Minute        // 一段识别最多等多久
	silentPeak     = 64                     // 整段峰值低于它当没录到声音（麦克风静音、选错设备），不送去识别
	maxQueued      = 8                      // 最多积压几段等识别
	maxQueuedBytes = 64 << 20               // 积压等识别的录音最多占多少内存（16 kHz 约 35 分钟）；只有一段时不限
	// 说完自动结束（Settings.SilenceStopMs）：按 20 ms 一帧判断有没有声音，门限照 dictate（vad.rs）的 −45 dBFS；
	// 累计有声音的帧够 speechToArm 才算「开口说过话」，之前的静音不计（不会一开始就自己结束）。
	vadFrameMs  = 20
	speechToArm = 200 * time.Millisecond
	// 自动结束后这么短时间内再按热键（按一下开始、再按一下结束的用法），当作用户本来想按的「结束」，不开新的一段。
	autoStopGrace = 1500 * time.Millisecond
)

// vadThreshold 是一帧（20 ms）均方值的门限：−45 dBFS。
var vadThreshold = math.Pow(32768*math.Pow(10, -45.0/20), 2)

// DictationStatus 是语音输入的实时状态，界面和托盘按它显示。
type DictationStatus struct {
	State   string           `json:"state"`             // idle / recording / transcribing
	Source  string           `json:"source,omitempty"`  // 正在录的这段是热键还是界面按钮开始的
	Since   time.Time        `json:"since,omitempty"`   // 这段录音开始的时间
	Level   float64          `json:"level"`             // 最近的输入电平（0–1，峰值）
	Pending int              `json:"pending"`           // 还在识别或排队等识别的段数
	Live    bool             `json:"live,omitempty"`    // 正在录的这段在边说边出字
	Preview string           `json:"preview,omitempty"` // 边说边出字的预览（只显示，不送出）；出结果或取消后清空
	Last    *DictationResult `json:"last,omitempty"`    // 最近一段的结果
	Tooltip string           `json:"tooltip"`           // 托盘图标的提示文字
	// Retryable：现在能「重新识别上一段」（开着保留录音、有保留的录音、没在录也没在识别）。
	Retryable bool `json:"retryable,omitempty"`
}

// DictationResult 是一段语音输入的结果。
type DictationResult struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Text     string    `json:"text,omitempty"`
	Message  string    `json:"message"`            // 送到了哪里，或失败的原因
	Warning  bool      `json:"warning,omitempty"`  // 成功了但没完全按设置做到（比如只复制没粘贴）
	EntryID  string    `json:"entryId,omitempty"`  // 记进历史的那一条
	CanRetry bool      `json:"canRetry,omitempty"` // 这次失败对应的录音仍是保留的那段
}

type recording struct {
	id      uint64
	live    *transcribe.Live // 在 dict.mu 和 r.mu 下接入，之后不变
	liveErr string           // 想边说边出字但没开成的原因
	gen     uint64
	keepGen uint64 // 开始时保留录音的代数：之后清除过就不再保留这段
	source  string
	hold    bool // 热键按住说话：松开热键就结束
	start   time.Time
	max     time.Duration // 到点自动结束（Settings.MaxSeconds）
	model   dictModel
	set     Settings
	stop    func() error
	timer   *time.Timer
	done    chan struct{} // 关闭后电平协程退出

	mu    sync.Mutex
	pcm   bytes.Buffer
	peak  int // 整段峰值
	level int // 上次报电平之后的峰值
	quiet int // 开头连续静音的字节数

	// 说完自动结束用：当前这一帧的累计，和整段的说话 / 末尾静音时长。只记数，不存多余的音频。
	frameN, frameLen int
	frameSum         float64
	speech, trailing time.Duration
}

func (r *recording) write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	limit := int(r.max.Seconds()+5) * r.model.rate * 2
	if r.pcm.Len()+len(p) > limit { // 到上限后的数据不要了（计时器会结束这段）
		return
	}
	if r.frameLen == 0 {
		r.frameLen = max(1, r.model.rate*vadFrameMs/1000)
	}
	r.pcm.Write(p)
	if r.live != nil {
		r.live.Write(p) // 不阻塞
	}
	for i := 0; i+1 < len(p); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(p[i:])))
		if v < 0 {
			v = -v
		}
		r.peak = max(r.peak, v)
		r.level = max(r.level, v)
		r.frameSum += float64(v) * float64(v)
		if r.frameN++; r.frameN == r.frameLen {
			if r.frameSum/float64(r.frameN) >= vadThreshold {
				r.speech += vadFrameMs * time.Millisecond
				r.trailing = 0
			} else {
				r.trailing += vadFrameMs * time.Millisecond
			}
			r.frameN, r.frameSum = 0, 0
		}
	}
	if r.peak < silentPeak {
		r.quiet = r.pcm.Len()
	}
}

func (r *recording) takeLevel() (float64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.level
	r.level = 0
	return float64(l) / 32768, r.peak >= silentPeak
}

// saidAndPaused：开口说过话，而且之后已经连续静音 d 了。
func (r *recording) saidAndPaused(d time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.speech >= speechToArm && r.trailing >= d
}

type job struct {
	recID    uint64
	live     *transcribe.Live
	liveErr  string
	gen      uint64
	retry    bool   // 用保留的录音重新识别
	keepErr  string // 没能保留这段录音的原因
	stopNote string // 自动结束的原因（到了时长上限、说完静音）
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
	pendBytes int // 排队和识别中的录音一共多少字节
	last      *DictationResult
	gen       uint64             // Cancel 加一：排队中旧一代的段直接丢掉
	cancelJob context.CancelFunc // 正在识别的那段
	jobs      chan *job

	nextID    uint64
	preview   string // 边说边出字的预览，属于 previewID 那段录音
	previewID uint64
	lives     map[*transcribe.Live]context.CancelFunc // 还开着的实时识别会话（录音中、排队中、识别中）
	autoStop  time.Time                               // 最近一次自动结束「按一下开始」的热键录音的时间
}

// dictModel 是这次语音输入用的模型。
type dictModel struct {
	profile  string
	label    string
	rate     int
	realtime bool // 能边说边出字
}

// Dictation 返回语音输入的当前状态。
func (c *Core) Dictation() DictationStatus {
	d := &c.dict
	d.mu.Lock()
	defer d.mu.Unlock()
	st := DictationStatus{State: "idle", Pending: d.pending, Last: d.last, Preview: d.preview}
	if d.pending > 0 {
		st.State = "transcribing"
	}
	if d.rec != nil {
		st.State, st.Source, st.Since, st.Level, st.Live = "recording", d.rec.source, d.rec.start, d.level, d.rec.live != nil
	}
	switch {
	case st.State == "recording" && st.Preview != "":
		st.Tooltip = "Vox：" + tail(st.Preview, 40) + "（" + stopHint(d.rec) + "）"
	case st.State == "recording":
		st.Tooltip = "Vox：正在录音，" + stopHint(d.rec)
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

// DictationStatus 再加上能不能重新识别。读设置文件和保留的录音，只在空闲时做（录音时电平每 100 ms 推一次，不用每次都读），
// 而且在 dict.mu 外面做（keptAudio.save 先拿自己的锁再拿 dict.mu）。
func (c *Core) dictationStatus() DictationStatus {
	st := c.Dictation()
	if st.State == "idle" {
		set, err := c.settings.get()
		st.Retryable = err == nil && set.KeepAudio && c.kept.exists()
	}
	return st
}

// tail 取最后 n 个字（托盘提示放不下长句）。
func tail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}

// stopHint 说明正在录的这段怎么结束。
func stopHint(r *recording) string {
	switch {
	case r.hold:
		return "松开热键结束"
	case r.source == SourceHotkey:
		return "再按一次热键结束"
	case r.source == SourceTray:
		return "在托盘菜单里点「结束并识别」"
	}
	return "在窗口里点「结束并识别」"
}

func (c *Core) dictationChanged() { c.emit("dictation", c.dictationStatus()) }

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
		return dictModel{profile: m.Profile, label: m.Label, rate: m.Rate, realtime: m.Realtime}, nil
	}
	return dictModel{}, fmt.Errorf("选的识别模型 %s 已经不在了（渠道或模型被删了），请重新选一个", st.Model)
}

// StartRecording 开始录一段。已经在录时：热键再按一次 = 结束这段（按一下开始、再按一下结束的用法；
// 按住说话时也靠它兜底：有的桌面只发「按下」不发「松开」）。
func (c *Core) StartRecording(source string) error {
	d := &c.dict
	d.mu.Lock()
	if d.rec != nil {
		rec := d.rec
		d.mu.Unlock()
		if source == SourceHotkey {
			c.stopRecording(rec, "")
		}
		return nil
	}
	if source == SourceHotkey && !d.autoStop.IsZero() && time.Since(d.autoStop) < autoStopGrace {
		// 刚自动结束了一段（说完静音 / 到了上限），用户这一下本来是想结束它：不再开新的一段。
		d.autoStop = time.Time{}
		d.mu.Unlock()
		return nil
	}
	gen := d.gen
	d.mu.Unlock()

	// 保存上一段时，kept.save 会在文件锁内检查 dict 的取消状态。
	// 在拿 dict.mu 之前读取，避免连续说话时两把锁互相等待。
	keepGen := c.kept.generation()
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
	r := &recording{source: source, hold: source == SourceHotkey && st.HotkeyMode == HotkeyHold, start: time.Now(), max: time.Duration(st.MaxSeconds) * time.Second,
		model: m, set: st, done: make(chan struct{})}
	d.mu.Lock()
	if d.rec != nil || d.gen != gen || c.closing.Load() {
		d.mu.Unlock()
		return nil
	}
	r.gen = d.gen
	r.keepGen = keepGen
	d.nextID++
	r.id = d.nextID
	d.rec = r // 先占住，录音设备打开期间的「松开」也能找到这段
	d.level = 0
	d.preview, d.previewID = "", r.id
	d.mu.Unlock()

	stop, err := c.recorder.Record(st.Microphone, m.rate, r.write)
	// 在同一把锁下把 stop 交给 detach。打开期间已取消的录音由这里单独收尾。
	d.mu.Lock()
	if d.rec != r {
		d.mu.Unlock()
		if err == nil {
			_ = stop()
		}
		return nil
	}
	if err != nil {
		d.rec = nil
		d.mu.Unlock()
		close(r.done)
		c.fail(err)
		return err
	}
	r.stop = stop
	r.timer = time.AfterFunc(r.max, func() {
		c.stopRecording(r, fmt.Sprintf("（录音到了 %d 秒上限，自动结束）", int(r.max.Seconds())))
	})
	d.mu.Unlock()
	c.dictationChanged()
	go c.watchLevel(r)
	return nil
}

// openLiveLocked 只在确认收到声音、排除误触后调用。持有 dict.mu，与结束 / 取消互斥。
// Stream 只创建本地会话，连接服务商由底座另起协程完成。
func (c *Core) openLiveLocked(r *recording) {
	ctx, cancel := context.WithTimeout(c.ctx, r.max+transcribeWait)
	set := r.set
	live, err := transcribe.Stream(ctx, c.currentTenant(), r.model.profile, transcribe.StreamOptions{
		Language: set.Language,
		OnPartial: func(p transcribe.Partial) {
			text := CleanText(p.Text, set.StripPunctuation, set.SentenceBreak)
			c.dict.mu.Lock()
			cur := c.dict.previewID == r.id
			if cur {
				c.dict.preview = text
			}
			c.dict.mu.Unlock()
			if cur {
				c.dictationChanged()
			}
		},
	})
	if err != nil {
		cancel()
		r.liveErr = explainTranscribeError(err)
		return
	}
	d := &c.dict
	if d.lives == nil {
		d.lives = map[*transcribe.Live]context.CancelFunc{}
	}
	d.lives[live] = cancel
	// 补发开头的录音，与麦克风回调在同一把锁下交接，避免漏发或重发。
	// 说话前的静音最多带一秒，避免长时间安静后一下塞满会话队列。
	r.mu.Lock()
	defer r.mu.Unlock()
	live.Write(r.pcm.Bytes()[max(0, r.quiet-r.model.rate*2):])
	r.live = live
}

// dropLive 关掉一个实时识别会话（幂等，nil 什么也不做）。
func (c *Core) dropLive(l *transcribe.Live) {
	if l == nil {
		return
	}
	c.dict.mu.Lock()
	cancel := c.dict.lives[l]
	delete(c.dict.lives, l)
	c.dict.mu.Unlock()
	l.Cancel()
	if cancel != nil {
		cancel()
	}
}

func (c *Core) watchLevel(r *recording) {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	wantLive := r.set.Streaming && r.model.realtime
	for {
		select {
		case <-r.done:
			return
		case <-t.C:
			l, audible := r.takeLevel()
			c.dict.mu.Lock()
			cur := c.dict.rec == r && c.dict.gen == r.gen
			if cur {
				c.dict.level = l
				if wantLive && audible && time.Since(r.start) >= minRecording {
					wantLive = false
					c.openLiveLocked(r)
				}
			}
			c.dict.mu.Unlock()
			if !cur {
				continue
			}
			c.dictationChanged()
			if ms := r.set.SilenceStopMs; ms > 0 && r.saidAndPaused(time.Duration(ms)*time.Millisecond) {
				// 和手动结束、取消、热键同时发生也没关系：detach 只让其中一个摘下这段。
				c.stopRecording(r, fmt.Sprintf("（说完后静音 %.1f 秒，自动结束）", float64(ms)/1000))
				return
			}
		}
	}
}

// StopRecording 结束正在录的这段，交给后台识别。没在录时什么也不做。
func (c *Core) StopRecording() { c.stopRecording(nil, "") }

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
	if r.stop == nil {
		return r, errors.New("录音结束时设备尚未就绪")
	}
	return r, r.stop()
}

// note 非空 = 自动结束（到了时长上限、说完静音），写进结果里。
func (c *Core) stopRecording(want *recording, note string) {
	r, err := c.detach(want)
	if r == nil {
		return
	}
	if note != "" && r.source == SourceHotkey && !r.hold {
		c.dict.mu.Lock()
		c.dict.autoStop = time.Now()
		c.dict.mu.Unlock()
	}
	dur := time.Since(r.start)
	r.mu.Lock()
	pcm, peak := r.pcm.Bytes(), r.peak
	r.mu.Unlock()
	if err != nil || dur < minRecording || len(pcm) == 0 || peak < silentPeak {
		c.dropLive(r.live) // 不送去识别：实时会话立刻关掉
		c.dict.mu.Lock()
		if c.dict.previewID == r.id {
			c.dict.preview, c.dict.previewID = "", 0
		}
		c.dict.mu.Unlock()
	} else if r.live != nil {
		r.live.Close() // 说完了：模型定稿最后一句，后台识别时去取
	}
	switch {
	case err != nil:
		c.fail(fmt.Errorf("录音中断：%v", err))
		return
	case dur < minRecording:
		c.finish(DictationResult{OK: true, Message: "按得太短（不到 0.3 秒），当作误触，没有识别"})
		return
	case len(pcm) == 0:
		c.fail(errors.New("没有收到任何录音数据：请检查" + micName(r.set.Microphone)))
		return
	case peak < silentPeak:
		c.fail(errors.New("没有录到声音：麦克风可能静音了，或者选的输入设备不对（现在录的是" + micName(r.set.Microphone) + "）"))
		return
	}
	d := &c.dict
	j := &job{recID: r.id, live: r.live, liveErr: r.liveErr, gen: r.gen, stopNote: note, source: r.source, model: r.model, set: r.set, pcm: pcm, duration: dur, released: time.Now()}
	if r.set.KeepAudio {
		// 写之前再查：开关还开着、这段没被取消、也没在退出（见 keep.go）。
		saved, err := c.kept.save(r.keepGen, r.id, wavFile(pcm, r.model.rate), func() bool {
			st, err := c.settings.get()
			d.mu.Lock()
			defer d.mu.Unlock()
			return err == nil && st.KeepAudio && r.gen == d.gen && !c.closing.Load()
		})
		if err != nil {
			j.keepErr = err.Error()
		}
		if saved {
			defer c.emit("changed", nil) // 窗口一直开着时也要刷新保留的录音和重试按钮
		}
	}
	if err := c.enqueue(j); err != nil {
		c.dropLive(j.live)
		if !errors.Is(err, context.Canceled) {
			c.fail(err)
		}
		return
	}
	c.dictationChanged()
}

// enqueue 把一段交给后台识别。检查和入队在同一把锁下，两个重试请求不能同时通过。
func (c *Core) enqueue(j *job) error {
	d := &c.dict
	d.mu.Lock()
	defer d.mu.Unlock()
	if c.closing.Load() || j.gen != d.gen {
		return context.Canceled
	}
	if j.retry && (d.rec != nil || d.pending != 0) {
		return errors.New("录音或识别还没完成，请稍后再重新识别")
	}
	if d.pending >= maxQueued || (d.pending > 0 && d.pendBytes+len(j.pcm) > maxQueuedBytes) {
		return errors.New("前面还有好几段在识别，这段没有排上，请稍后再说")
	}
	d.pending++
	d.pendBytes += len(j.pcm)
	// 和 Close 在同一把锁下发送，队列容量为 maxQueued。
	d.jobs <- j
	return nil
}

// Retry 用保留的录音、按现在的设置（模型、语种、输出）重新识别一次，结果照常记进历史。
// 重新识别的结果不自动粘贴（那时焦点在哪个窗口说不准，免得粘错地方），只复制到剪贴板；
// 同一时刻只排一段重新识别，免得连点几下重复输出。
func (c *Core) Retry(source string) error {
	c.dict.mu.Lock()
	gen := c.dict.gen
	c.dict.mu.Unlock()
	st, err := c.settings.get()
	if err != nil {
		return err
	}
	if !st.KeepAudio {
		return errors.New("没有打开「保留最近一段录音」，没有可以重新识别的录音")
	}
	wav, err := c.kept.load()
	if err != nil {
		return err
	}
	m, err := c.pickModel(st)
	if err != nil {
		return err
	}
	pcm, err := transcribe.PCMFromWAV(wav, m.rate)
	if err != nil {
		return fmt.Errorf("保留的录音不能交给 %s：%v", m.label, err)
	}
	dur := time.Duration(len(pcm)/2) * time.Second / time.Duration(m.rate)
	if err := c.enqueue(&job{gen: gen, retry: true, source: source, model: m, set: st, pcm: pcm, duration: dur, released: time.Now()}); err != nil {
		return err
	}
	c.dictationChanged()
	return nil
}

func micName(id string) string {
	if id == "" {
		return "系统默认输入设备"
	}
	return "设备 " + id
}

// hotkeyReleased 处理热键松开：正在录的是按住说话开始的那段就结束它；其他情况（按一下开始的用法、
// 从窗口或托盘开始的录音）不管。
func (c *Core) hotkeyReleased() {
	c.dict.mu.Lock()
	r := c.dict.rec
	c.dict.mu.Unlock()
	if r != nil && r.hold {
		c.stopRecording(r, "")
	}
}

// CancelDictation 丢掉正在录的这段，并取消正在识别和排队中的段。
func (c *Core) CancelDictation() {
	d := &c.dict
	d.mu.Lock()
	d.gen++
	r, pending := d.rec, d.pending
	cancel := d.cancelJob
	lives := d.lives
	d.lives = nil
	d.preview, d.previewID = "", 0
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// 录音中、排队中、识别中的实时会话都关掉（上游连接随之断开），不等后台协程轮到它们。
	for l, stop := range lives {
		l.Cancel()
		stop()
	}
	if r != nil {
		c.detach(r)
	}
	if r != nil || pending > 0 {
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
		c.dict.pendBytes -= len(j.pcm)
		c.dict.mu.Unlock()
		c.dictationChanged()
	}
}

func (c *Core) process(j *job) {
	d := &c.dict
	ctx, cancel := context.WithTimeout(c.ctx, transcribeWait)
	defer cancel()
	defer c.dropLive(j.live) // 这段识别完（或被取消）实时会话就不要了
	d.mu.Lock()
	if j.gen != d.gen {
		d.mu.Unlock()
		return // 排队时被取消了（CancelDictation 已经报过「已取消」）
	}
	d.cancelJob = cancel
	d.mu.Unlock()
	cancelled := func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return j.gen != d.gen || c.closing.Load()
	}
	defer func() {
		d.mu.Lock()
		d.cancelJob = nil
		if d.previewID == j.recID {
			d.preview = "" // 预览到此为止，结果在 Last 里
		}
		d.mu.Unlock()
	}()

	var res transcribe.Result
	var err error
	liveNote := j.stopNote
	if j.liveErr != "" {
		liveNote += "（实时识别没开成：" + j.liveErr + "，改用整段识别）"
	}
	if j.live != nil {
		res, err = j.live.Wait(ctx)
		if err != nil && !cancelled() && ctx.Err() == nil && canFallBack(err) {
			// 用整段录音再识别一次（已经实时送过的那部分音频服务商可能也计了费）。
			liveNote += "（实时识别中断：" + explainTranscribeError(err) + "，已改用整段识别）"
			res, err = c.transcribeWhole(ctx, j)
		}
	} else {
		res, err = c.transcribeWhole(ctx, j)
	}
	if cancelled() {
		return
	}
	entry := HistoryEntry{Time: j.released.Add(-j.duration), DurationMs: j.duration.Milliseconds(), LatencyMs: time.Since(j.released).Milliseconds(),
		Model: j.model.label, Retry: j.retry, Realtime: j.live != nil}
	if j.retry {
		entry.Time = j.released
	}
	if err != nil {
		if errors.Is(err, context.Canceled) && c.ctx.Err() == nil {
			return // 用户取消（已经报过）；退出时的取消也不记
		}
		if c.ctx.Err() != nil {
			return
		}
		entry.Error = explainTranscribeError(err)
		e, herr := c.record(entry)
		msg := "识别失败：" + entry.Error + liveNote
		if herr != nil {
			msg += "（" + herr.Error() + "）"
		}
		canRetry := j.set.KeepAudio && c.kept.matches(j.recID)
		if j.keepErr != "" {
			msg += "（没能保留这段录音：" + j.keepErr + "）"
		} else if canRetry {
			msg += "。录音已保留，可以换个设置后「重新识别上一段」"
		}
		c.finish(DictationResult{Message: msg, EntryID: e.ID, CanRetry: canRetry})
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
	switch {
	case mode == OutputPaste && j.retry:
		mode, note = OutputClipboard, "（重新识别的结果不自动粘贴，免得粘到别的窗口）"
	case mode == OutputPaste && j.source == SourceWindow:
		mode, note = OutputClipboard, "（从 Vox 窗口里开始的录音不自动粘贴，免得粘进 Vox 自己）"
	}
	if j.keepErr != "" {
		note += "（没能保留这段录音：" + j.keepErr + "）"
	}
	note += liveNote
	del, derr := c.output.Deliver(ctx, text, mode)
	if cancelled() {
		return // 取消可能发生在写剪贴板或等候粘贴时，不能又报成功、把文字记进历史
	}
	r := DictationResult{OK: true, Text: text, Message: del.Summary + note, Warning: del.Warning}
	if derr != nil {
		r.Warning, r.Message = true, "识别出来了，但没能送出："+derr.Error()+"。文字在历史里，可以从那里复制"
		entry.Delivery = "没送出：" + derr.Error()
	} else {
		entry.Delivery = del.Summary
	}
	if j.retry {
		entry.Delivery = "重新识别，" + entry.Delivery
	}
	if liveNote != "" {
		entry.Delivery += liveNote
	}
	e, herr := c.record(entry)
	r.EntryID = e.ID
	if herr != nil {
		r.Warning = true
		r.Message += "；" + herr.Error()
	}
	if j.keepErr != "" {
		r.Warning = true
	}
	c.finish(r)
	c.emit("history", nil)
}

// transcribeWhole 整段识别。j.pcm 总是原始录音（保留的录音也是），按这次的设置整理一次再送，重新识别不会叠加增益。
func (c *Core) transcribeWhole(ctx context.Context, j *job) (transcribe.Result, error) {
	pcm := j.pcm
	if j.set.CleanAudio {
		pcm = cleanPCM(pcm, j.model.rate)
	}
	return transcribe.WAV(ctx, c.currentTenant(), j.model.profile, wavFile(pcm, j.model.rate), transcribe.Options{Language: j.set.Language})
}

// canFallBack：实时识别失败后值不值得改用整段识别再试一次。服务商明确拒绝的（密钥、权限、模型、额度、参数、内容审核）
// 再试也一样，直接报；取消不试；断网、丢帧、服务端出错这类试一次。
func canFallBack(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, contract.ErrBadInput) || errors.Is(err, transcribe.ErrTurn) {
		return false
	}
	var ue *contract.UpstreamError
	if errors.As(err, &ue) {
		return ue.Class == contract.UpstreamFailure
	}
	return true
}

// record 记一条历史，再按现在的上限删掉多出来的旧记录。
func (c *Core) record(e HistoryEntry) (HistoryEntry, error) {
	e, err := c.history.Append(e)
	if err != nil {
		return e, fmt.Errorf("没能记进历史：%w", err)
	}
	if st, serr := c.settings.get(); serr == nil && st.HistoryLimit > 0 {
		if _, err := c.history.Trim(st.HistoryLimit); err != nil {
			return e, fmt.Errorf("记进了历史，但没能按上限删掉旧记录：%w", err)
		}
	}
	return e, nil
}

// explainTranscribeError 把识别错误换成用户能照着处理的话。
func explainTranscribeError(err error) string {
	var ue *contract.UpstreamError
	var netErr net.Error
	switch {
	case errors.Is(err, transcribe.ErrUnfinished):
		return "服务商结束了会话，还有文字没有定稿"
	case errors.Is(err, transcribe.ErrTurn):
		return "服务商报告单句识别失败，未自动重试（" + err.Error() + "）"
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
