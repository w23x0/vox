// Command dictate 是 Vox 的语音输入插件进程：自己管录音状态机、识别调用、
// 文字清理、输出、插件自己的历史和页面状态；模型密钥和桌面能力由宿主提供。
package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/plugin"
)

const (
	minRecording = 300 * time.Millisecond
	silentPeak   = 64
	maxHistory   = 200
	sourceHotkey = "hotkey"
	sourceWindow = "window"
	hotkeyAction = "dictate"

	// 说完自动结束（silenceStopMs）：按 20 ms 一帧判断有没有声音，−45 dBFS；累计有声够 speechToArm 才计。
	vadFrameMs  = 20
	speechToArm = 200 * time.Millisecond
)

var vadThreshold = math.Pow(32768*math.Pow(10, -45.0/20), 2)

type hostClient struct {
	send func(plugin.Message) error
	mu   sync.Mutex
	next uint64
	pend map[uint64]chan callResult
}

type callResult struct {
	raw json.RawMessage
	err error
}

func newHostClient(send func(plugin.Message) error) *hostClient {
	return &hostClient{send: send, pend: map[uint64]chan callResult{}}
}

func (c *hostClient) call(method string, params any, out any) error {
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan callResult, 1)
	c.pend[id] = ch
	c.mu.Unlock()
	if err := c.send(plugin.Message{Op: "call", Call: id, Method: method, Value: raw}); err != nil {
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return err
	}
	timer := time.NewTimer(150 * time.Second)
	defer timer.Stop()
	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.raw) > 0 && string(res.raw) != "null" {
			if err := json.Unmarshal(res.raw, out); err != nil {
				return fmt.Errorf("宿主能力 %s 返回了无法解析的结果：%w", method, err)
			}
		}
		return nil
	case <-timer.C:
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return fmt.Errorf("宿主能力 %s 等待超时", method)
	}
}

func (c *hostClient) resolve(m plugin.Message) {
	c.mu.Lock()
	ch := c.pend[m.Call]
	delete(c.pend, m.Call)
	c.mu.Unlock()
	if ch == nil {
		return
	}
	if m.Error != "" {
		ch <- callResult{err: errors.New(m.Error)}
		return
	}
	ch <- callResult{raw: append(json.RawMessage(nil), m.Value...)}
}

func (c *hostClient) closeAll(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ch := range c.pend {
		select {
		case ch <- callResult{err: err}:
		default:
		}
		delete(c.pend, id)
	}
}

type settings struct {
	Model            string
	Language         string
	Output           string
	HotkeyMode       string
	Microphone       string
	StripPunctuation bool
	SentenceBreak    bool
	CleanAudio       bool
	KeepAudio        bool
	HistoryLimit     int
	MaxSeconds       int
	Streaming        bool
	SilenceStopMs    int
}

func boolSetting(v map[string]string, key string, def bool) bool {
	s := strings.ToLower(strings.TrimSpace(v[key]))
	switch s {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}

func intSetting(v map[string]string, key string, def int) int {
	s := strings.TrimSpace(v[key])
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func parseSettings(v map[string]string) settings {
	s := settings{
		Model:            strings.TrimSpace(v["model"]),
		Language:         strings.TrimSpace(v["language"]),
		Output:           strings.TrimSpace(v["output"]),
		HotkeyMode:       strings.TrimSpace(v["hotkeyMode"]),
		Microphone:       strings.TrimSpace(v["microphone"]),
		StripPunctuation: boolSetting(v, "stripPunctuation", true),
		SentenceBreak:    boolSetting(v, "sentenceBreak", false),
		CleanAudio:       boolSetting(v, "cleanAudio", true),
		KeepAudio:        boolSetting(v, "keepAudio", false),
		HistoryLimit:     intSetting(v, "historyLimit", 0),
		MaxSeconds:       intSetting(v, "maxSeconds", 300),
		Streaming:        boolSetting(v, "streaming", true),
		SilenceStopMs:    intSetting(v, "silenceStopMs", 0),
	}
	if s.Output == "" {
		s.Output = "paste"
	}
	if s.HotkeyMode != "toggle" {
		s.HotkeyMode = "hold"
	}
	if s.MaxSeconds < 10 {
		s.MaxSeconds = 10
	}
	if s.MaxSeconds > 1200 {
		s.MaxSeconds = 1200
	}
	if s.SilenceStopMs != 0 && s.SilenceStopMs < 500 {
		s.SilenceStopMs = 500
	}
	if s.SilenceStopMs > 10000 {
		s.SilenceStopMs = 10000
	}
	return s
}

type transcribeModel struct {
	Profile      string   `json:"profile"`
	Label        string   `json:"label"`
	Languages    []string `json:"languages,omitempty"`
	AutoLanguage bool     `json:"autoLanguage"`
	AnyLanguage  bool     `json:"anyLanguage,omitempty"`
	Rate         int      `json:"rate"`
	Realtime     bool     `json:"realtime,omitempty"`
	Unavailable  string   `json:"unavailable,omitempty"`
}

func (m transcribeModel) canLanguage(lang string) bool {
	if lang == "" || lang == "auto" {
		return m.AutoLanguage
	}
	return m.AnyLanguage || slices.Contains(m.Languages, lang)
}

type selectedModel struct {
	profile  string
	label    string
	rate     int
	realtime bool
}

func pickModel(set settings, models []transcribeModel) (selectedModel, error) {
	if set.Model == "" {
		return selectedModel{}, errors.New("还没有选语音识别模型，请先配置识别模型")
	}
	for _, m := range models {
		if m.Profile != set.Model {
			continue
		}
		if m.Unavailable != "" {
			return selectedModel{}, fmt.Errorf("识别模型 %s 现在用不了：%s", m.Label, m.Unavailable)
		}
		if !m.canLanguage(set.Language) {
			return selectedModel{}, fmt.Errorf("识别模型 %s 不支持所选的语种 %q，请换一个语种或模型", m.Label, set.Language)
		}
		rate := m.Rate
		if rate == 0 {
			rate = 16000
		}
		return selectedModel{profile: m.Profile, label: m.Label, rate: rate, realtime: m.Realtime}, nil
	}
	return selectedModel{}, fmt.Errorf("选的识别模型 %s 已经不在了（渠道或模型被删了），请重新选一个", set.Model)
}

type dictationStatus struct {
	State     string           `json:"state"`
	Source    string           `json:"source,omitempty"`
	Since     time.Time        `json:"since,omitempty"`
	Level     float64          `json:"level"`
	Pending   int              `json:"pending"`
	Live      bool             `json:"live,omitempty"`
	Preview   string           `json:"preview,omitempty"`
	Last      *dictationResult `json:"last,omitempty"`
	Retryable bool             `json:"retryable,omitempty"`
}

type dictationResult struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Text     string    `json:"text,omitempty"`
	Message  string    `json:"message"`
	Warning  bool      `json:"warning,omitempty"`
	EntryID  string    `json:"entryId,omitempty"`
	CanRetry bool      `json:"canRetry,omitempty"`
}

type hotkeyState struct {
	Supported    bool   `json:"supported"`
	Reason       string `json:"reason,omitempty"`
	Checking     bool   `json:"checking"`
	Active       bool   `json:"active"`
	Binding      bool   `json:"binding"`
	Trigger      string `json:"trigger,omitempty"`
	CanConfigure bool   `json:"canConfigure"`
	Error        string `json:"error,omitempty"`
}

type pluginHotkeyStatus struct {
	Hotkey hotkeyState `json:"hotkey"`
	Mode   string      `json:"mode"`
}

type viewValue struct {
	Dictation  dictationStatus `json:"dictation"`
	Hotkey     hotkeyState     `json:"hotkey"`
	HotkeyMode string          `json:"hotkeyMode"`
	Model      string          `json:"model"`
	Query      string          `json:"query"`
	History    historyPage     `json:"history"`
	Problem    string          `json:"problem,omitempty"`
}

type viewEvent struct {
	Record          string  `json:"record,omitempty"`
	Retry           bool    `json:"retry,omitempty"`
	Copy            string  `json:"copy,omitempty"`
	Delete          string  `json:"delete,omitempty"`
	Query           *string `json:"query,omitempty"`
	HotkeyEnabled   *bool   `json:"hotkeyEnabled,omitempty"`
	ConfigureHotkey bool    `json:"configureHotkey,omitempty"`
	HotkeyMode      *string `json:"hotkeyMode,omitempty"`
}

type liveResult struct {
	text string
	err  string
}

type recording struct {
	id      uint64
	gen     uint64
	source  string
	hold    bool
	started time.Time
	rate    int
	model   selectedModel
	set     settings
	max     time.Duration
	timer   *time.Timer
	pcm     bytes.Buffer
	peak    int
	level   int

	frameN, frameLen int
	frameSum         float64
	speech, trailing time.Duration

	liveQueue  chan []byte
	liveDone   chan liveResult
	liveID     string
	liveBroken bool
}

type transcribeJob struct {
	recID      uint64
	gen        uint64
	source     string
	set        settings
	model      selectedModel
	pcm        []byte
	rate       int
	duration   time.Duration
	released   time.Time
	retry      bool
	keepErr    string
	stopNote   string
	liveDone   chan liveResult
	liveID     string
	liveBroken bool
}

type keptMeta struct {
	Rate       int       `json:"rate"`
	DurationMs int64     `json:"durationMs"`
	Released   time.Time `json:"released"`
	RecID      uint64    `json:"recId"`
}

type keptAudio struct {
	Meta keptMeta
	PCM  []byte
}

type controlKind int

const (
	ctrlInit controlKind = iota
	ctrlStart
	ctrlStop
	ctrlCancel
	ctrlRetry
	ctrlHotkey
	ctrlEvent
	ctrlHotkeyStatus
	ctrlHotkeyStatusOnly
)

type control struct {
	kind    controlKind
	source  string
	recID   uint64
	note    string
	pressed bool
	event   viewEvent
}

type app struct {
	client   *hostClient
	send     func(plugin.Message) error
	dataDir  string
	hist     *historyStore
	keepPath string
	metaPath string

	mu          sync.Mutex
	set         settings
	settingsRaw map[string]string
	rec         *recording
	pending     int
	nextRecID   uint64
	generation  uint64
	last        *dictationResult
	query       string
	problem     string
	hotkey      hotkeyState
	kept        *keptAudio
	closed      bool
	ctrl        chan control

	previewID string
	preview   string
	statePath string
	hotkeyOn  bool
	liveIDs   map[string]bool
}

func pluginDataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "vox", "dictate")
	}
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".local", "share", "vox", "dictate")
}

func newApp(send func(plugin.Message) error, raw map[string]string) *app {
	dir := pluginDataDir()
	a := &app{
		client:      newHostClient(send),
		send:        send,
		dataDir:     dir,
		hist:        newHistoryStore(filepath.Join(dir, "history.jsonl")),
		keepPath:    filepath.Join(dir, "kept.pcm"),
		metaPath:    filepath.Join(dir, "kept.json"),
		statePath:   filepath.Join(dir, "state.json"),
		set:         parseSettings(raw),
		settingsRaw: raw,
		ctrl:        make(chan control, 64),
		liveIDs:     map[string]bool{},
	}
	a.hotkeyOn = a.loadHotkeyState()
	if a.set.KeepAudio {
		a.kept = a.loadKept()
	} else {
		a.clearKept()
	}
	return a
}

func (a *app) loadHotkeyState() bool {
	b, err := os.ReadFile(a.statePath)
	if err != nil {
		return false
	}
	var st struct {
		HotkeyEnabled bool `json:"hotkeyEnabled"`
	}
	return json.Unmarshal(b, &st) == nil && st.HotkeyEnabled
}

func (a *app) saveHotkeyState(on bool) {
	raw, _ := json.Marshal(map[string]bool{"hotkeyEnabled": on})
	_ = writeFileAtomic(a.statePath, append(raw, '\n'))
}

func (a *app) enqueue(c control) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	select {
	case a.ctrl <- c:
	default:
		// 控制操作很短，队列满通常意味着已经卡住，丢掉比阻塞 stdin 更安全。
	}
}

func (a *app) controller() {
	for c := range a.ctrl {
		switch c.kind {
		case ctrlInit:
			a.doInit()
		case ctrlStart:
			a.doStart(c.source)
		case ctrlStop:
			a.doStop(c.recID, c.note)
		case ctrlCancel:
			a.doCancel()
		case ctrlRetry:
			a.doRetry()
		case ctrlHotkey:
			a.doHotkey(c.pressed)
		case ctrlEvent:
			a.handleEvent(c.event)
		case ctrlHotkeyStatus:
			_, _ = a.refreshHotkeyStatus()
		case ctrlHotkeyStatusOnly:
			a.setProblem("")
			_, _ = a.refreshHotkeyStatus()
		}
	}
}

func (a *app) doInit() {
	_ = a.client.call("hotkey.subscribe", map[string]any{"action": hotkeyAction, "description": "dictate：说话"}, nil)
	a.mu.Lock()
	saved := a.hotkeyOn
	a.mu.Unlock()
	if saved {
		go func() {
			var st hotkeyState
			if err := a.client.call("hotkey.enable", map[string]any{"action": hotkeyAction, "enabled": true}, &st); err != nil {
				a.mu.Lock()
				a.hotkeyOn = false
				a.mu.Unlock()
				a.saveHotkeyState(false)
			}
			a.enqueue(control{kind: ctrlHotkeyStatusOnly})
		}()
		return
	}
	_, _ = a.refreshHotkeyStatus()
}

func (a *app) refreshHotkeyStatus() (pluginHotkeyStatus, error) {
	var st pluginHotkeyStatus
	err := a.client.call("hotkey.status", map[string]any{"action": hotkeyAction}, &st)
	if err == nil {
		a.mu.Lock()
		a.hotkey = st.Hotkey
		checking := st.Hotkey.Checking
		a.mu.Unlock()
		if checking {
			time.AfterFunc(200*time.Millisecond, func() {
				a.enqueue(control{kind: ctrlHotkeyStatus})
			})
		}
	}
	a.pushView()
	return st, err
}

func (a *app) listModels() ([]transcribeModel, error) {
	var models []transcribeModel
	err := a.client.call("models.transcribe.list", map[string]any{}, &models)
	return models, err
}

func (a *app) pushView() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	st := dictationStatus{State: "idle", Pending: a.pending, Last: a.last, Preview: a.preview, Live: a.previewID != ""}
	if a.pending > 0 {
		st.State = "transcribing"
	}
	if a.rec != nil {
		st.State = "recording"
		st.Source = a.rec.source
		st.Since = a.rec.started
		st.Level = float64(a.rec.level) / 32768
	}
	if a.rec == nil && a.pending == 0 && a.set.KeepAudio && a.kept != nil {
		st.Retryable = true
	}
	val := viewValue{
		Dictation:  st,
		Hotkey:     a.hotkey,
		HotkeyMode: a.set.HotkeyMode,
		Model:      a.set.Model,
		Query:      a.query,
		History:    a.hist.list(a.query, maxHistory),
		Problem:    a.problem,
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return
	}
	if len(raw) > plugin.MaxLine-1024 {
		val.History = a.hist.list(a.query, 20)
		raw, err = json.Marshal(val)
		if err != nil {
			return
		}
	}
	_ = a.send(plugin.Message{Op: "view", ID: "main", Value: raw})
}

func (a *app) setProblem(msg string) {
	a.mu.Lock()
	a.problem = msg
	a.mu.Unlock()
	a.pushView()
}

func (a *app) finishResult(r dictationResult) {
	r.At = time.Now()
	a.mu.Lock()
	a.last = &r
	a.problem = ""
	a.mu.Unlock()
	a.pushView()
	if !r.OK || r.Warning {
		body := r.Message
		go func() {
			_ = a.client.call("notify.show", map[string]string{"summary": "dictate", "body": body}, nil)
		}()
	}
}

func (a *app) fail(msg string) { a.finishResult(dictationResult{Message: msg}) }

func micName(id string) string {
	if id == "" {
		return "系统默认输入设备"
	}
	return "设备 " + id
}

func (a *app) doStart(source string) {
	a.mu.Lock()
	if a.closed || a.rec != nil {
		a.mu.Unlock()
		return
	}
	set := a.set
	gen := a.generation
	a.mu.Unlock()

	models, err := a.listModels()
	if err != nil {
		a.fail(err.Error())
		return
	}
	model, err := pickModel(set, models)
	if err != nil {
		a.fail(err.Error())
		return
	}
	a.mu.Lock()
	if a.closed || a.rec != nil || a.generation != gen {
		a.mu.Unlock()
		return
	}
	a.nextRecID++
	maxDur := time.Duration(set.MaxSeconds) * time.Second
	rec := &recording{id: a.nextRecID, gen: gen, source: source, hold: source == sourceHotkey && set.HotkeyMode == "hold",
		started: time.Now(), rate: model.rate, model: model, set: set, max: maxDur}
	a.rec = rec
	a.problem = ""
	a.preview, a.previewID = "", ""
	a.mu.Unlock()

	if _, err := a.client.callRaw("microphone.start", map[string]any{"device": set.Microphone, "rate": model.rate}); err != nil {
		a.mu.Lock()
		if a.rec == rec {
			a.rec = nil
		}
		a.mu.Unlock()
		a.fail(err.Error())
		return
	}
	a.mu.Lock()
	if a.rec == rec {
		rec.timer = time.AfterFunc(rec.max, func() {
			a.enqueue(control{kind: ctrlStop, recID: rec.id, note: fmt.Sprintf("（录音到了 %d 秒上限，自动结束）", int(rec.max.Seconds()))})
		})
	}
	a.mu.Unlock()
	a.pushView()
}

// callRaw 和 hostClient.call 一样等待结果，只是不需要 JSON 反序列化目标。
func (c *hostClient) callRaw(method string, params any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan callResult, 1)
	c.pend[id] = ch
	c.mu.Unlock()
	if err := c.send(plugin.Message{Op: "call", Call: id, Method: method, Value: raw}); err != nil {
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return nil, err
	}
	timer := time.NewTimer(150 * time.Second)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.raw, res.err
	case <-timer.C:
		c.mu.Lock()
		delete(c.pend, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("宿主能力 %s 等待超时", method)
	}
}

// callRaw 在 hostClient 上，只是 call 的一个薄包装，方便不需要结果类型的调用。
func (a *app) callMethod(method string, params any) error {
	_, err := a.client.callRaw(method, params)
	return err
}

func (a *app) doStop(recID uint64, note string) {
	a.mu.Lock()
	rec := a.rec
	if rec == nil || (recID != 0 && rec.id != recID) {
		a.mu.Unlock()
		return
	}
	if rec.timer != nil {
		rec.timer.Stop()
	}
	a.mu.Unlock()
	dur := time.Since(rec.started)

	// 宿主把最后一段声音送完才回 result，在那之前 a.rec 要留着接收，否则会丢掉尾音。
	_, stopErr := a.client.callRaw("microphone.stop", map[string]any{})

	a.mu.Lock()
	if a.rec != rec {
		a.mu.Unlock()
		return
	}
	a.rec = nil
	if rec.liveQueue != nil {
		close(rec.liveQueue)
		rec.liveQueue = nil
	}
	pcm := append([]byte(nil), rec.pcm.Bytes()...)
	peak, set, model := rec.peak, rec.set, rec.model
	liveDone, liveID, liveBroken := rec.liveDone, rec.liveID, rec.liveBroken
	a.mu.Unlock()

	if stopErr != nil {
		a.fail("录音中断：" + stopErr.Error())
		return
	}
	if dur < minRecording {
		if liveID != "" {
			_ = a.callMethod("models.transcribe.cancel", map[string]string{"id": liveID})
		}
		a.clearPreview(liveID)
		a.finishResult(dictationResult{OK: true, Message: "按得太短（不到 0.3 秒），当作误触，没有识别"})
		return
	}
	if len(pcm) == 0 {
		a.clearPreview(liveID)
		a.fail("没有收到任何录音数据：请检查" + micName(set.Microphone))
		return
	}
	if peak < silentPeak {
		a.clearPreview(liveID)
		a.fail("没有录到声音：麦克风可能静音了，或者选的输入设备不对（现在录的是" + micName(set.Microphone) + "）")
		return
	}
	released := time.Now()
	keepErr := ""
	if set.KeepAudio {
		if err := a.saveKept(rec, pcm, dur, released); err != nil {
			keepErr = err.Error()
		}
	}
	a.mu.Lock()
	a.pending++
	a.mu.Unlock()
	a.pushView()
	go a.runJob(transcribeJob{recID: rec.id, gen: rec.gen, source: rec.source, set: set, model: model,
		pcm: pcm, rate: rec.rate, duration: dur, released: released, keepErr: keepErr, stopNote: note,
		liveDone: liveDone, liveID: liveID, liveBroken: liveBroken})
}

func (a *app) clearPreview(liveID string) {
	a.mu.Lock()
	if liveID == "" || a.previewID == liveID {
		a.preview, a.previewID = "", ""
	}
	a.mu.Unlock()
}

func (a *app) doCancel() {
	a.mu.Lock()
	a.generation++
	rec := a.rec
	a.rec = nil
	pending := a.pending
	if rec != nil && rec.timer != nil {
		rec.timer.Stop()
	}
	if rec != nil && rec.liveQueue != nil {
		close(rec.liveQueue)
		rec.liveQueue = nil
	}
	ids := make([]string, 0, len(a.liveIDs))
	for id := range a.liveIDs {
		ids = append(ids, id)
	}
	a.preview, a.previewID = "", ""
	a.mu.Unlock()
	for _, id := range ids {
		_ = a.callMethod("models.transcribe.cancel", map[string]string{"id": id})
	}
	if rec != nil {
		_, _ = a.client.callRaw("microphone.stop", map[string]any{})
	}
	if rec != nil || pending > 0 {
		a.finishResult(dictationResult{OK: true, Message: "已取消"})
	} else {
		a.pushView()
	}
}

func (a *app) doHotkey(pressed bool) {
	a.mu.Lock()
	mode := a.set.HotkeyMode
	rec := a.rec
	hold := rec != nil && rec.hold
	a.mu.Unlock()
	if mode == "toggle" {
		if !pressed {
			return
		}
		if rec == nil {
			a.doStart(sourceHotkey)
		} else {
			a.doStop(rec.id, "")
		}
		return
	}
	if pressed {
		if rec == nil {
			a.doStart(sourceHotkey)
		}
		return
	}
	if hold {
		a.doStop(rec.id, "")
	}
}

func (a *app) doRetry() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	if a.rec != nil || a.pending != 0 {
		a.mu.Unlock()
		a.setProblem("录音或识别还没完成，请稍后再重新识别")
		return
	}
	set := a.set
	gen := a.generation
	a.mu.Unlock()
	if !set.KeepAudio {
		a.setProblem("没有打开「保留最近一段录音」，没有可以重新识别的录音")
		return
	}
	kept := a.getKept()
	if kept == nil {
		a.setProblem("没有保留的录音可以重新识别")
		return
	}
	models, err := a.listModels()
	if err != nil {
		a.setProblem(err.Error())
		return
	}
	model, err := pickModel(set, models)
	if err != nil {
		a.setProblem(err.Error())
		return
	}
	a.mu.Lock()
	if a.closed || a.generation != gen || a.rec != nil || a.pending != 0 {
		a.mu.Unlock()
		return
	}
	a.pending++
	a.problem = ""
	a.mu.Unlock()
	a.pushView()
	go a.runJob(transcribeJob{recID: kept.Meta.RecID, gen: gen, source: sourceWindow, set: set, model: model,
		pcm: kept.PCM, rate: kept.Meta.Rate, duration: time.Duration(kept.Meta.DurationMs) * time.Millisecond,
		released: time.Now(), retry: true})
}

func (a *app) deliver(text, mode string) (string, bool, error) {
	var out struct {
		Summary string `json:"summary"`
		Warning bool   `json:"warning"`
	}
	switch mode {
	case "history":
		return "只记进历史", false, nil
	case "clipboard":
		if err := a.client.call("output.copy", map[string]string{"text": text}, &out); err != nil {
			return "", false, err
		}
		if out.Summary == "" {
			out.Summary = "已复制到剪贴板"
		}
		return out.Summary, out.Warning, nil
	default:
		if err := a.client.call("output.paste", map[string]string{"text": text}, &out); err != nil {
			return "", false, err
		}
		if out.Summary == "" {
			out.Summary = "已粘贴"
		}
		return out.Summary, out.Warning, nil
	}
}

func fatalLiveError(msg string) bool {
	for _, s := range []string{"不认这把密钥", "没有权限", "没有这个模型", "不接受这次请求", "被服务商限流"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (a *app) runJob(job transcribeJob) {
	defer func() {
		a.mu.Lock()
		if a.pending > 0 {
			a.pending--
		}
		a.mu.Unlock()
		a.pushView()
	}()
	a.mu.Lock()
	canceled := a.closed || job.gen != a.generation
	a.mu.Unlock()
	if canceled {
		return
	}
	var res struct {
		Text string `json:"text"`
	}
	var err error
	note := job.stopNote
	usedLive := false
	if job.liveDone != nil {
		lr := <-job.liveDone
		a.mu.Lock()
		canceled = a.closed || job.gen != a.generation
		a.mu.Unlock()
		if canceled {
			a.clearPreview(job.liveID)
			return
		}
		if lr.err == "" && !job.liveBroken {
			res.Text = lr.text
			usedLive = true
		} else if job.liveBroken {
			note += "（实时识别中断：录音帧积压，已改用整段识别）"
		} else if lr.err == "" {
			note += "（实时识别中断：已改用整段识别）"
		} else if fatalLiveError(lr.err) {
			err = errors.New(lr.err)
		} else {
			note += "（实时识别中断：" + lr.err + "，已改用整段识别）"
		}
	}
	if err == nil && !usedLive {
		pcm := job.pcm
		if job.set.CleanAudio {
			pcm = cleanPCM(pcm, job.rate)
		}
		err = a.client.call("models.transcribe", map[string]any{
			"profile": job.model.profile, "language": job.set.Language, "rate": job.rate, "pcm": pcm,
		}, &res)
	}
	a.clearPreview(job.liveID)
	a.mu.Lock()
	canceled = a.closed || job.gen != a.generation
	a.mu.Unlock()
	if canceled {
		return
	}
	entry := historyEntry{
		Time:       job.released.Add(-job.duration),
		DurationMs: job.duration.Milliseconds(),
		LatencyMs:  time.Since(job.released).Milliseconds(),
		Model:      job.model.label,
		Retry:      job.retry,
		Realtime:   job.liveDone != nil,
	}
	if job.retry {
		entry.Time = job.released
	}
	if err != nil {
		entry.Error = err.Error()
		saved, herr := a.hist.append(entry)
		msg := "识别失败：" + entry.Error + note
		if herr != nil {
			msg += "（没能记进历史：" + herr.Error() + "）"
		}
		canRetry := job.set.KeepAudio && a.keptMatches(job.recID)
		if job.keepErr != "" {
			msg += "（没能保留这段录音：" + job.keepErr + "）"
		} else if canRetry {
			msg += "。录音已保留，可以换个设置后「重新识别上一段」"
		}
		a.finishResult(dictationResult{Message: msg, EntryID: saved.ID, CanRetry: canRetry})
		return
	}
	text := cleanText(res.Text, job.set.StripPunctuation, job.set.SentenceBreak)
	if strings.TrimSpace(text) == "" {
		a.finishResult(dictationResult{OK: true, Warning: true, Message: "没有识别出文字（录音里可能没人说话）"})
		return
	}
	entry.Text = text
	mode := job.set.Output
	if mode == "paste" && job.retry {
		mode = "clipboard"
		note += "（重新识别的结果不自动粘贴，免得粘到别的窗口）"
	}
	if mode == "paste" && job.source == sourceWindow {
		mode = "clipboard"
		note += "（不是用热键开始的录音不自动粘贴，免得粘错窗口）"
	}
	if job.keepErr != "" {
		note += "（没能保留这段录音：" + job.keepErr + "）"
	}
	summary, warning, derr := a.deliver(text, mode)
	r := dictationResult{OK: true, Text: text, Message: summary + note, Warning: warning}
	if derr != nil {
		r.Warning = true
		r.Message = "识别出来了，但没能送出：" + derr.Error() + "。文字在历史里，可以从那里复制"
		entry.Delivery = "没送出：" + derr.Error()
	} else {
		entry.Delivery = summary
	}
	if job.retry {
		entry.Delivery = "重新识别，" + entry.Delivery
	}
	if note != "" {
		entry.Delivery += note
	}
	if saved, herr := a.hist.append(entry); herr != nil {
		r.Warning = true
		r.Message += "；没能记进历史：" + herr.Error()
	} else {
		r.EntryID = saved.ID
		if job.set.HistoryLimit > 0 {
			if _, terr := a.hist.trim(job.set.HistoryLimit); terr != nil {
				r.Warning = true
				r.Message += "；没能按上限删掉旧记录：" + terr.Error()
			}
		}
	}
	a.finishResult(r)
}

func (a *app) handleEvent(e viewEvent) {
	switch {
	case e.Record == "start":
		a.doStart(sourceWindow)
	case e.Record == "stop":
		a.doStop(0, "")
	case e.Record == "cancel":
		a.doCancel()
	case e.Record != "":
		a.setProblem("录音操作只能是 start、stop 或 cancel")
	case e.Retry:
		a.doRetry()
	case e.Copy != "":
		id := e.Copy
		a.mu.Lock()
		a.problem = ""
		a.mu.Unlock()
		go a.copyEntry(id)
	case e.Delete != "":
		if err := a.hist.delete(e.Delete); err != nil {
			a.setProblem(err.Error())
		} else {
			a.mu.Lock()
			a.problem = ""
			a.mu.Unlock()
			a.pushView()
		}
	case e.Query != nil:
		a.mu.Lock()
		a.query = *e.Query
		a.problem = ""
		a.mu.Unlock()
		a.pushView()
	case e.HotkeyEnabled != nil:
		on := *e.HotkeyEnabled
		var st hotkeyState
		if err := a.client.call("hotkey.enable", map[string]any{"action": hotkeyAction, "enabled": on}, &st); err != nil {
			a.mu.Lock()
			a.hotkeyOn = false
			a.mu.Unlock()
			a.saveHotkeyState(false)
			a.setProblem(err.Error())
		} else {
			a.mu.Lock()
			a.hotkeyOn = on
			a.problem = ""
			a.mu.Unlock()
			a.saveHotkeyState(on)
		}
		_, _ = a.refreshHotkeyStatus()
	case e.ConfigureHotkey:
		if err := a.callMethod("hotkey.configure", map[string]any{"action": hotkeyAction}); err != nil {
			a.setProblem(err.Error())
		} else {
			a.mu.Lock()
			a.problem = ""
			a.mu.Unlock()
			_, _ = a.refreshHotkeyStatus()
		}
	case e.HotkeyMode != nil:
		mode := strings.TrimSpace(*e.HotkeyMode)
		if mode != "hold" && mode != "toggle" {
			a.setProblem("热键用法只能是 hold 或 toggle")
			return
		}
		a.mu.Lock()
		a.set.HotkeyMode = mode
		a.settingsRaw["hotkeyMode"] = mode
		a.problem = ""
		a.mu.Unlock()
		a.pushView()
	default:
		a.setProblem("dictate 页没有说明要做什么")
	}
}

func (a *app) copyEntry(id string) {
	e, ok := a.hist.get(id)
	if !ok {
		a.setProblem("这条历史已经不在了")
		return
	}
	if e.Text == "" {
		a.setProblem("这条没有识别出文字，没什么可复制的")
		return
	}
	if err := a.callMethod("output.copy", map[string]string{"text": e.Text}); err != nil {
		a.setProblem(err.Error())
		return
	}
	a.mu.Lock()
	a.problem = ""
	a.mu.Unlock()
	a.pushView()
}

func (a *app) handleAudio(m plugin.Message) {
	if m.ID != "microphone" {
		return
	}
	var b64 string
	if json.Unmarshal(m.Value, &b64) != nil || b64 == "" {
		return
	}
	pcm, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(pcm) == 0 {
		return
	}
	var stopNote string
	var stopRecID uint64
	a.mu.Lock()
	rec := a.rec
	if rec == nil {
		a.mu.Unlock()
		return
	}
	limit := int(rec.max.Seconds()+5) * rec.rate * 2
	if rec.pcm.Len()+len(pcm) > limit {
		a.mu.Unlock()
		return
	}
	if rec.frameLen == 0 {
		rec.frameLen = max(1, rec.rate*vadFrameMs/1000)
	}
	rec.pcm.Write(pcm)
	if rec.liveQueue != nil {
		cp := append([]byte(nil), pcm...)
		select {
		case rec.liveQueue <- cp:
		default:
			close(rec.liveQueue)
			rec.liveQueue = nil
			rec.liveBroken = true
		}
	}
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
		if v < 0 {
			v = -v
		}
		if v > rec.peak {
			rec.peak = v
		}
		if v > rec.level {
			rec.level = v
		}
		rec.frameSum += float64(v) * float64(v)
		if rec.frameN++; rec.frameN == rec.frameLen {
			if rec.frameSum/float64(rec.frameN) >= vadThreshold {
				rec.speech += vadFrameMs * time.Millisecond
				rec.trailing = 0
			} else {
				rec.trailing += vadFrameMs * time.Millisecond
			}
			rec.frameN, rec.frameSum = 0, 0
		}
	}
	if rec.liveQueue == nil && !rec.liveBroken && rec.set.Streaming && rec.model.realtime &&
		time.Since(rec.started) >= minRecording && rec.peak >= silentPeak {
		rec.liveQueue = make(chan []byte, 4096)
		rec.liveDone = make(chan liveResult, 1)
		prefix := append([]byte(nil), rec.pcm.Bytes()...)
		if maxPrefix := rec.rate * 2 * 2; len(prefix) > maxPrefix {
			prefix = prefix[len(prefix)-maxPrefix:]
		}
		go a.runLive(rec.id, rec.gen, rec.model, rec.set, prefix, rec.liveQueue, rec.liveDone)
	}
	if ms := rec.set.SilenceStopMs; ms > 0 && rec.speech >= speechToArm && rec.trailing >= time.Duration(ms)*time.Millisecond {
		stopNote = fmt.Sprintf("（说完后静音 %.1f 秒，自动结束）", float64(ms)/1000)
		stopRecID = rec.id
	}
	a.mu.Unlock()
	if stopNote != "" {
		a.enqueue(control{kind: ctrlStop, recID: stopRecID, note: stopNote})
	}
}

func (a *app) handleTranscript(m plugin.Message) {
	var v struct {
		Text  string `json:"text"`
		Final string `json:"final"`
	}
	if json.Unmarshal(m.Value, &v) != nil {
		return
	}
	a.mu.Lock()
	text := cleanText(v.Text, a.set.StripPunctuation, a.set.SentenceBreak)
	if a.previewID == m.ID {
		a.preview = text
	}
	a.mu.Unlock()
	a.pushView()
}

// runLive 开启并持续写入一次实时识别会话，队列关闭（录音结束）后取定稿。
func (a *app) runLive(recID, gen uint64, model selectedModel, set settings, prefix []byte, queue chan []byte, done chan liveResult) {
	var result liveResult
	var id string
	defer func() {
		if id != "" {
			a.mu.Lock()
			delete(a.liveIDs, id)
			if a.previewID == id {
				a.preview, a.previewID = "", ""
			}
			a.mu.Unlock()
			a.pushView()
		}
		done <- result
	}()
	var started struct {
		ID   string `json:"id"`
		Rate int    `json:"rate"`
	}
	if err := a.client.call("models.transcribe.start", map[string]any{
		"profile": model.profile, "language": set.Language, "rate": model.rate,
	}, &started); err != nil {
		a.mu.Lock()
		if rec := a.rec; rec != nil && rec.id == recID && rec.liveQueue == queue {
			rec.liveQueue = nil
			close(queue)
		}
		a.mu.Unlock()
		result.err = err.Error()
		return
	}
	id = started.ID
	a.mu.Lock()
	cur := !a.closed && a.generation == gen
	if cur {
		a.liveIDs[id] = true
		a.previewID = id
		a.preview = ""
		if a.rec != nil && a.rec.id == recID {
			a.rec.liveID = id
		}
	}
	a.mu.Unlock()
	if !cur {
		_ = a.callMethod("models.transcribe.cancel", map[string]string{"id": id})
		result.err = "已取消"
		return
	}
	var writeErr error
	send := func(pcm []byte) error {
		for len(pcm) > 0 {
			n := min(len(pcm), 64<<10)
			if n%2 != 0 {
				n--
			}
			if err := a.client.call("models.transcribe.write", map[string]any{"id": id, "pcm": pcm[:n]}, nil); err != nil {
				return err
			}
			pcm = pcm[n:]
		}
		return nil
	}
	if err := send(prefix); err != nil {
		writeErr = err
	}
	for pcm := range queue {
		if writeErr != nil {
			continue
		}
		if err := send(pcm); err != nil {
			writeErr = err
		}
	}
	a.mu.Lock()
	canceled := a.closed || a.generation != gen
	a.mu.Unlock()
	if canceled {
		_ = a.callMethod("models.transcribe.cancel", map[string]string{"id": id})
		result.err = "已取消"
		return
	}
	if writeErr != nil {
		_ = a.callMethod("models.transcribe.cancel", map[string]string{"id": id})
		result.err = writeErr.Error()
		return
	}
	var fin struct {
		Text string `json:"text"`
	}
	if err := a.client.call("models.transcribe.finish", map[string]string{"id": id}, &fin); err != nil {
		result.err = err.Error()
		return
	}
	result.text = fin.Text
}

func (a *app) loadKept() *keptAudio {
	metaRaw, err := os.ReadFile(a.metaPath)
	if err != nil {
		return nil
	}
	var meta keptMeta
	if json.Unmarshal(metaRaw, &meta) != nil || meta.Rate < 8000 || meta.Rate > 192000 {
		return nil
	}
	pcm, err := os.ReadFile(a.keepPath)
	if err != nil || len(pcm) == 0 {
		return nil
	}
	return &keptAudio{Meta: meta, PCM: pcm}
}

func (a *app) saveKept(rec *recording, pcm []byte, dur time.Duration, released time.Time) error {
	meta := keptMeta{Rate: rec.rate, DurationMs: dur.Milliseconds(), Released: released, RecID: rec.id}
	if err := writeFileAtomic(a.keepPath, pcm); err != nil {
		return err
	}
	mb, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(a.metaPath, append(mb, '\n')); err != nil {
		return err
	}
	a.mu.Lock()
	a.kept = &keptAudio{Meta: meta, PCM: append([]byte(nil), pcm...)}
	a.mu.Unlock()
	return nil
}

func (a *app) getKept() *keptAudio {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept == nil {
		return nil
	}
	return &keptAudio{Meta: a.kept.Meta, PCM: append([]byte(nil), a.kept.PCM...)}
}

func (a *app) keptMatches(recID uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kept != nil && a.kept.Meta.RecID == recID
}

func (a *app) clearKept() {
	_ = os.Remove(a.keepPath)
	_ = os.Remove(a.metaPath)
	a.mu.Lock()
	a.kept = nil
	a.mu.Unlock()
}

func (a *app) close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	rec := a.rec
	a.rec = nil
	if rec != nil && rec.timer != nil {
		rec.timer.Stop()
	}
	close(a.ctrl)
	a.mu.Unlock()
	a.client.closeAll(errors.New("宿主连接已关闭"))
}

func (a *app) handleViewEvent(raw json.RawMessage) {
	var e viewEvent
	if len(raw) == 0 || plugin.Decode(raw, &e) != nil {
		a.setProblem("dictate 页发来了无法识别的操作")
		return
	}
	a.enqueue(control{kind: ctrlEvent, event: e})
}

func run(input io.Reader, output io.Writer) error {
	var wmu sync.Mutex
	enc := json.NewEncoder(output)
	enc.SetEscapeHTML(false)
	send := func(m plugin.Message) error {
		wmu.Lock()
		defer wmu.Unlock()
		return enc.Encode(m)
	}
	sc := bufio.NewScanner(input)
	sc.Buffer(nil, plugin.MaxLine)
	if !sc.Scan() {
		return errors.New("缺少启动信息")
	}
	var first plugin.Message
	if err := plugin.Decode(sc.Bytes(), &first); err != nil || first.Op != "start" {
		return errors.New("缺少启动信息")
	}
	settingsRaw := first.Settings
	if settingsRaw == nil {
		settingsRaw = map[string]string{}
	}
	a := newApp(send, settingsRaw)
	go a.controller()
	defer a.close()
	if err := send(plugin.Message{Op: "ready"}); err != nil {
		return err
	}
	a.pushView()
	a.enqueue(control{kind: ctrlInit})
	for sc.Scan() {
		var m plugin.Message
		if err := plugin.Decode(sc.Bytes(), &m); err != nil {
			return errors.New("插件收到无法识别的消息")
		}
		switch m.Op {
		case "result":
			a.client.resolve(m)
		case "audio":
			a.handleAudio(m)
		case "transcript":
			a.handleTranscript(m)
		case "hotkey":
			if m.ID == hotkeyAction {
				a.enqueue(control{kind: ctrlHotkey, pressed: m.Pressed})
			}
		case "event":
			if m.ID == "main" {
				a.handleViewEvent(m.Value)
			}
		case "pause":
			// 暂停只停对外发送；插件自己的录音、识别和本机历史继续。
		case "status", "view", "deliver", "end", "candidates", "ready":
			// 主机发来的其他通知这里不需要。
		case "":
			// 忽略空操作。
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return nil
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "dictate:", err)
		os.Exit(1)
	}
}
