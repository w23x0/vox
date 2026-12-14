package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// 语音输入的设置存在配置目录（和渠道同一个目录）的 app-dictation.json 里，权限 0600。
// 和渠道文件一样：文件坏了原样留着，读和写都报错，不拿缺省值把它冲掉。

const settingsFile = "app-dictation.json"

// 全局热键怎么用。
const (
	HotkeyHold   = "hold"   // 按住说话，松开结束
	HotkeyToggle = "toggle" // 按一下开始，再按一下结束
)

// 文字送到哪里。
const (
	OutputPaste     = "paste"     // 写剪贴板 + 模拟粘贴到当前窗口（粘不上时留在剪贴板）
	OutputClipboard = "clipboard" // 只写剪贴板
	OutputHistory   = "history"   // 只记历史
)

// Settings 是语音输入的设置。
type Settings struct {
	Model    string `json:"model"`              // 识别模型的 profile 名（"<渠道 ID>/<模型名>"）；空 = 还没选
	Language string `json:"language,omitempty"` // 语种提示，空 = 自动识别
	Output   string `json:"output"`
	// StripPunctuation：标点换成空格（dictate 的默认做法）；SentenceBreak：句末标点换成换行（要先开 StripPunctuation）。
	StripPunctuation bool `json:"stripPunctuation"`
	SentenceBreak    bool `json:"sentenceBreak"`
	// Hotkey：启用全局热键。上次启用成功时为 true，启动时自动重新绑定（桌面记得按键，一般不再弹框）。
	Hotkey bool `json:"hotkey"`
	// HotkeyMode：hold（按住说话，缺省）或 toggle（按一下开始、再按一下结束）。
	HotkeyMode string `json:"hotkeyMode"`
	// Microphone：录音设备的系统内部名（audio.Device.ID）；空 = 跟着系统默认输入设备走。
	Microphone string `json:"microphone,omitempty"`
	// HistoryLimit：历史最多留几条（超过删最旧的）；0 = 不限。读不懂的行不算、不删。
	HistoryLimit int `json:"historyLimit,omitempty"`
	// Streaming：模型能边说边出字（声明了 Duplex 识别）时，边录边识别、显示预览；关掉或模型不能时松开后整段识别。缺省开。
	Streaming bool `json:"streaming"`
	// KeepAudio：在本机保留最近一段录音（只留一段），可以换设置重新识别。缺省关；关掉时立刻删掉保留的录音。
	KeepAudio bool `json:"keepAudio,omitempty"`
	// CleanAudio：整段识别前自动调音量、裁掉首尾静音（见 audioproc.go）。缺省开；关掉时送出的就是录下的原始录音。
	CleanAudio bool `json:"cleanAudio"`
	// MaxSeconds：一段录音最长多少秒，到点自动结束并识别（热键卡住、忘了结束）。缺省 300。
	MaxSeconds int `json:"maxSeconds"`
	// SilenceStopMs：开口说过话之后，连续静音这么久自动结束并识别；0 = 不自动结束（缺省）。
	SilenceStopMs int `json:"silenceStopMs,omitempty"`
}

// 历史条数上限的范围（0 = 不限）。
const (
	minHistoryLimit = 10
	maxHistoryLimit = 100000
)

// 录音时长上限（秒）和说完自动结束的静音时长（毫秒）的范围。时长上限决定一段录音最多占多少内存
// （16 kHz 时每分钟约 1.9 MB），各家整段识别接口也只收几分钟。
const (
	minMaxSeconds     = 10
	maxMaxSeconds     = 1200
	defaultMaxSeconds = 300
	minSilenceStop    = 500
	maxSilenceStop    = 10000
)

// DefaultSettings 是还没有设置文件时的设置。
func DefaultSettings() Settings {
	return Settings{Output: OutputPaste, StripPunctuation: true, HotkeyMode: HotkeyHold, Streaming: true, CleanAudio: true, MaxSeconds: defaultMaxSeconds}
}

func (s Settings) validate() error {
	switch s.Output {
	case OutputPaste, OutputClipboard, OutputHistory:
	default:
		return fmt.Errorf("不认识的输出方式 %q（可选 paste / clipboard / history）", s.Output)
	}
	switch s.HotkeyMode {
	case HotkeyHold, HotkeyToggle:
	default:
		return fmt.Errorf("不认识的热键用法 %q（可选 hold / toggle）", s.HotkeyMode)
	}
	if s.HistoryLimit != 0 && (s.HistoryLimit < minHistoryLimit || s.HistoryLimit > maxHistoryLimit) {
		return fmt.Errorf("历史条数上限要在 %d 到 %d 之间（0 = 不限），收到 %d", minHistoryLimit, maxHistoryLimit, s.HistoryLimit)
	}
	if s.MaxSeconds < minMaxSeconds || s.MaxSeconds > maxMaxSeconds {
		return fmt.Errorf("录音时长上限要在 %d 到 %d 秒之间，收到 %d", minMaxSeconds, maxMaxSeconds, s.MaxSeconds)
	}
	if s.SilenceStopMs != 0 && (s.SilenceStopMs < minSilenceStop || s.SilenceStopMs > maxSilenceStop) {
		return fmt.Errorf("说完自动结束的静音时长要在 %d 到 %d 毫秒之间（0 = 不自动结束），收到 %d", minSilenceStop, maxSilenceStop, s.SilenceStopMs)
	}
	if s.SentenceBreak && !s.StripPunctuation {
		return errors.New("句末换行要先打开「去掉标点」")
	}
	return nil
}

type settingsStore struct {
	path string
	mu   sync.Mutex
}

func (s *settingsStore) load() (Settings, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultSettings(), nil
	}
	if err != nil {
		return Settings{}, err
	}
	st := new(DefaultSettings())
	if err := json.Unmarshal(b, &st); err != nil {
		return Settings{}, fmt.Errorf("设置文件 %s 内容损坏（没有改动它，请修好或挪走）：%w", s.path, err)
	}
	if st == nil {
		return Settings{}, fmt.Errorf("设置文件 %s 应为对象，不能是 null（没有改动它）", s.path)
	}
	if err := st.validate(); err != nil {
		return Settings{}, fmt.Errorf("设置文件 %s 内容不对（没有改动它，请修好或挪走）：%w", s.path, err)
	}
	return *st, nil
}

// update 读 → 改 → 检查 → 写。文件坏了不写。
func (s *settingsStore) update(fn func(*Settings) error) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load()
	if err != nil {
		return st, err
	}
	next := st
	if err := fn(&next); err != nil {
		return st, err
	}
	if err := next.validate(); err != nil {
		return st, err
	}
	if next == st {
		return st, nil
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return st, err
	}
	if err := writeFileAtomic(s.path, append(b, '\n')); err != nil {
		return st, err
	}
	return next, nil
}

func (s *settingsStore) get() (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

func newSettingsStore(dir string) *settingsStore {
	return &settingsStore{path: filepath.Join(dir, settingsFile)}
}
