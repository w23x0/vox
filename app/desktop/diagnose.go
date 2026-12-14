package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/transcribe"
)

// 自检：和 dictate doctor 用途相近，但只看桌面客户端用得到的几项（设置、识别模型和密钥、麦克风、全局热键、剪贴板 / 粘贴、托盘），
// 都用已有的状态，不录音、不调识别服务、不碰剪贴板，每项给一句能照着做的提示。
//
// 识别通路测试（TestModel）单独一个按钮：用户点了才发一段合成的 1 秒正弦音（不是用户录音）给选的识别模型，
// 会真的调用服务商、可能计费。不记历史、不粘贴、不碰剪贴板和保留的录音；报错里的密钥原文换成「***」。

// Check 是自检的一项。
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok / warn / error
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"` // 怎么处理
}

// Diagnosis 是自检的结果。
type Diagnosis struct {
	Checks []Check `json:"checks"`
	// Model 是识别通路测试会调用的模型（显示名）；空 = 现在没有能测的模型（原因在检查项里）。
	Model  string `json:"model,omitempty"`
	Target string `json:"target,omitempty"` // 绑定检查时的渠道版本和所选模型，供测试按钮原样传回
}

func testTarget(b *built, st Settings) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(b.stamp+"\x00"+st.Model+"\x00"+st.Language)))
}

// Diagnose 逐项检查。列麦克风要连音频服务，所以不放进 State，界面点「自检」时才调。
func (c *Core) Diagnose() Diagnosis {
	var d Diagnosis
	add := func(name, status, detail, hint string) {
		d.Checks = append(d.Checks, Check{Name: name, Status: status, Detail: detail, Hint: hint})
	}

	st, serr := c.settings.get()
	if serr != nil {
		add("设置", "error", serr.Error(), "修好或挪走设置文件后重新打开 Vox")
	}

	// 识别模型和密钥：pickModel 的检查和真正录音时一样（模型选了没有、渠道还在不在、密钥填了没有、语种支不支持）。
	if serr == nil {
		b := c.current()
		if m, err := c.pickModel(st); err != nil {
			hint := "到「语音输入」选一个识别模型"
			if strings.Contains(err.Error(), "密钥") {
				hint = "到「模型」页给这个渠道填密钥"
			}
			add("识别模型", "error", err.Error(), hint)
		} else {
			d.Model = m.label
			d.Target = testTarget(b, st)
			mode := "整段识别"
			if m.realtime && st.Streaming {
				mode = "边说边出字"
			}
			add("识别模型", "ok", m.label+"（"+mode+"），本地配置可用", "")
		}
	}

	// 麦克风：音频服务连不连得上、有没有输入设备、选的那个还在不在。
	if mics, err := c.recorder.Microphones(); err != nil {
		add("麦克风", "error", err.Error(), "确认 PipeWire（带 pipewire-pulse）或 PulseAudio 在运行")
	} else if len(mics) == 0 {
		add("麦克风", "error", "没有找到输入设备", "插上麦克风，或在系统声音设置里打开输入设备")
	} else if st.Microphone != "" && !slices.ContainsFunc(mics, func(m audio.Device) bool { return m.ID == st.Microphone }) {
		add("麦克风", "error", "选的麦克风 "+st.Microphone+" 现在不在", "在「语音输入」里换一个，或改回「系统默认」")
	} else {
		name := "系统默认输入设备"
		for _, m := range mics {
			if (st.Microphone == "" && m.Default) || m.ID == st.Microphone {
				name = m.Name
			}
		}
		add("麦克风", "ok", fmt.Sprintf("找到 %d 个输入设备，录音用 %s", len(mics), name), "")
	}

	// 全局热键（portal）。
	h := c.Hotkey()
	switch {
	case h.Checking:
		add("全局热键", "warn", "还在检查桌面是否支持", "稍后再点「自检」")
	case !h.Supported:
		add("全局热键", "warn", h.Reason, "可以用「开始录音」按钮或托盘菜单录音")
	case h.Active && h.Trigger == "":
		add("全局热键", "warn", "已启用，但桌面还没给它分配按键", "在「语音输入」点「更改按键」，或到系统快捷键设置里设一个")
	case h.Active:
		add("全局热键", "ok", "已启用："+h.Trigger, "")
	case h.Error != "":
		add("全局热键", "error", h.Error, "在「语音输入」重新勾选「全局热键」")
	default:
		add("全局热键", "warn", "没有启用", "在「语音输入」勾选「全局热键」")
	}

	// 剪贴板和粘贴工具：只在设置要用到时才算问题。
	t := c.output.Tools()
	tools := "剪贴板：" + orNone(t.Clipboard) + "；粘贴：" + orNone(t.Paste)
	switch {
	case st.Output == OutputHistory:
		add("剪贴板 / 粘贴", "ok", tools+"（现在只记历史，用不到）", "")
	case len(t.Clipboard) == 0:
		add("剪贴板 / 粘贴", "error", tools, t.Hint)
	case st.Output == OutputPaste && len(t.Paste) == 0:
		add("剪贴板 / 粘贴", "warn", tools, t.Hint)
	default:
		add("剪贴板 / 粘贴", "ok", tools, "")
	}

	if c.Tray() {
		add("托盘", "ok", "可用：关掉窗口后留在托盘", "")
	} else {
		add("托盘", "warn", "没有可用的托盘：关掉窗口即退出", "GNOME 需要装 AppIndicator 扩展；也可以开着窗口用")
	}
	return d
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "没找到"
	}
	return strings.Join(list, "、")
}

// ModelTest 是识别通路测试的结果。
type ModelTest struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	LatencyMs int64  `json:"latencyMs"`
	Text      string `json:"text,omitempty"` // 正弦音识别出来的内容没有意义，能返回就说明通路是通的
	Message   string `json:"message"`
}

const modelTestWait = time.Minute

// TestModel 发 1 秒合成的正弦音给现在选的识别模型（整段识别），看通路通不通。会调用服务商、可能计费，只在用户点了按钮时调。
// 不记历史、不粘贴、不碰剪贴板和保留的录音；同一时刻只测一次。
func (c *Core) TestModel(target string) (ModelTest, error) {
	if !c.testing.CompareAndSwap(false, true) {
		return ModelTest{}, errors.New("上一次测试还没结束")
	}
	defer c.testing.Store(false)
	st, err := c.settings.get()
	if err != nil {
		return ModelTest{}, err
	}
	b := c.current()
	configChanged := errors.New("识别配置已变化，请重新点「检查」确认要测试的模型")
	if target != testTarget(b, st) {
		return ModelTest{}, configChanged
	}
	m, err := c.pickModel(st)
	if err != nil {
		return ModelTest{}, err
	}
	// 测试可能计费。固定本次检查的模型、地址和密钥，避免临发请求时读到刚换上的配置。
	// 单次测试用独立租户，不阻塞用户编辑渠道。保留本次密钥用于过滤服务商回显。
	keys, err := c.store.Keys()
	if err != nil {
		return ModelTest{}, err
	}
	if c.current() != b {
		return ModelTest{}, configChanged
	}
	profiles, _ := channel.Build(b.chs, keys)
	profile, ok := profiles[m.profile]
	if !ok {
		return ModelTest{}, configChanged
	}
	tenant, err := c.eng.AddTenant(engine.TenantConfig{ID: "model-test", Profiles: map[string]engine.Profile{m.profile: profile}})
	if err != nil {
		return ModelTest{}, err
	}
	defer tenant.Close()
	redact := modelRedactor(keys)
	ctx, cancel := context.WithTimeout(c.ctx, modelTestWait)
	defer cancel()
	begin := time.Now()
	res, err := transcribe.WAV(ctx, tenant, m.profile, wavFile(testTone(m.rate), m.rate), transcribe.Options{Language: st.Language})
	t := ModelTest{Model: m.label, LatencyMs: time.Since(begin).Milliseconds()}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			t.Message = "等了 1 分钟没有结果，请检查网络，或换一个模型"
		} else {
			t.Message = redact(explainTranscribeError(err))
		}
		return t, nil
	}
	t.OK = true
	t.Text = redact(res.Text)
	t.Message = fmt.Sprintf("通路正常：%s 用 %.1f 秒返回了结果（测试音是正弦波，识别出的文字没有意义）", m.label, float64(t.LatencyMs)/1000)
	return t, nil
}

// testTone 是 1 秒 440 Hz、−20 dBFS 左右的正弦（照 dictate 的 self_test）。
func testTone(rate int) []byte {
	b := make([]byte, rate*2)
	for i := range rate {
		v := 0.1 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(v*32767)))
	}
	return b
}

// modelRedactor 使用请求发出时的密钥，返回之前清除或更换密钥也不会漏掉。
func modelRedactor(m map[string]string) func(string) string {
	var keys []string
	for _, k := range m {
		keys = append(keys, k)
	}
	for _, p := range channel.Protocols() {
		if p.KeyEnv != "" {
			keys = append(keys, os.Getenv(p.KeyEnv))
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
	return func(s string) string {
		for _, k := range keys {
			if k != "" {
				s = strings.ReplaceAll(s, k, "***")
			}
		}
		return s
	}
}
