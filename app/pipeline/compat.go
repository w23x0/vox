package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// Kind 是旧入口的命令名，只用于配置和标记结果。
type Kind string

const (
	Listen Kind = "listen"
	Speak  Kind = "speak"
)

// Config 保留旧的 Listen / Speak 设置。新调用方直接组合 Plan。
type Config struct {
	Kind    Kind   `json:"kind"`
	Program string `json:"program"` // Listen：要抓的程序 ID（audio.Program.ID）
	Mic     string `json:"mic"`     // Speak：麦克风设备 ID，空 = 系统默认输入
	Source  string `json:"source"`  // 源语种代码，空或 "auto" = 自动识别
	Target  string `json:"target"`  // 目标语种代码
	// Model 是用哪个模型（Models 里的 Name），空 = 按语种自动选（见 Pick）。
	Model string `json:"model"`
	// 输出开关，每项独立，至少开一项。
	// 启用 Captions 后通过 Caption 回调交付字幕。
	// Audio：声音输出。Listen 播到耳机（系统默认输出），Speak 送进虚拟麦克风。关掉时不要求模型出音频，也不开播放器；
	// 模型能只出文字时让它只出文字（会话参数 modality=text）。
	Captions bool `json:"captions"`
	Audio    bool `json:"audio"`
	// Output 是 Listen 的声音输出设备，空 = 系统默认输出。界面不暴露，留给命令行工具把声音导到临时设备。
	// Speak 总是输出到虚拟麦克风。
	Output string `json:"-"`
	// Peers 是开始时就对哪些配对的节点说话（机器身份，只有 Speak）；运行中用 AddPeer / RemovePeer 增减。不存盘。
	Peers []string `json:"-"`
}

// 状态值。
const (
	StateConnecting   = "connecting"
	StateRunning      = "running"
	StateReconnecting = "reconnecting"
	StateStopped      = "stopped"
	StateError        = "error"
)

// Status 是流水线状态变化。
type Status struct {
	Kind   Kind   `json:"kind"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	// Model 是本机这条流水线调的模型（开着本机输出时才有）。
	Model *ModelRef `json:"model,omitempty"`
	// Peers 是显式添加的各路配对节点状态。
	Peers []PeerStatus `json:"peers,omitempty"`
}

// ModelRef 是给人看的模型：渠道名和模型显示名。
type ModelRef struct {
	Channel string `json:"channel"`
	Title   string `json:"title"`
}

// Caption 是带流水线归属的一条字幕快照。
type Caption struct {
	Kind Kind `json:"kind"`
	contract.Caption
}

// Callbacks 接收流水线的输出。会在流水线自己的 goroutine 里被调用，实现应尽快返回。
type Callbacks struct {
	Status  func(Status)
	Caption func(Caption)
	// PluginInput 打开一个插件当声音输入（Config.Program / Mic 以 PluginInputPrefix 开头时用，name 是前缀后面的部分）；
	// 要 rate Hz 的 16 位单声道 PCM，交给 onData（不能阻塞）。nil = 不支持插件输入。
	PluginInput func(name string, rate int, onData func([]byte)) (Source, error)
	// TalkTo 连接显式添加的配对节点。nil = 不支持。
	TalkTo   func(context.Context, TalkRequest) (PeerTalk, error)
	PeerName func(id string) string
}

// PluginInputPrefix：输入 ID 以它开头表示声音来自插件。
const PluginInputPrefix = "plugin:"

// Source 保留旧插件输入的返回类型。
type Source = Device

// Start 将旧配置展开为一次输入、处理及所选去向。models 仅包含调用方允许使用的模型。
func Start(sys *audio.System, t *engine.Tenant, models []Model, cfg Config, cb Callbacks) (*Pipeline, error) {
	if cfg.Target == "" {
		return nil, errors.New("pipeline: target language is required")
	}
	local := cfg.Audio || cfg.Captions
	if !local && len(cfg.Peers) == 0 {
		return nil, ErrNoOutput
	}
	if len(cfg.Peers) != 0 && (cfg.Kind != Speak || cb.TalkTo == nil || slices.Contains(cfg.Peers, "")) {
		return nil, errors.New("这里不支持对配对的节点说话")
	}
	var input Input
	var playback Output
	var id string
	switch cfg.Kind {
	case Listen:
		if cfg.Program == "" {
			return nil, errors.New("请先选择要抓的程序")
		}
		id, input, playback = cfg.Program, Program(sys, cfg.Program), Playback(sys, cfg.Output)
	case Speak:
		id, input, playback = cfg.Mic, Microphone(sys, cfg.Mic), VirtualMic(sys)
	default:
		return nil, fmt.Errorf("pipeline: unknown kind %q", cfg.Kind)
	}
	if name, plugin := strings.CutPrefix(id, PluginInputPrefix); plugin {
		if cb.PluginInput == nil || name == "" {
			return nil, errors.New("这里不支持插件输入或插件名为空")
		}
		input = Capture(func(rate int, onData func([]byte)) (Device, error) {
			return cb.PluginInput(name, rate, onData)
		})
	}
	if cfg.Source == "auto" {
		cfg.Source = ""
	}
	m, err := Pick(models, cfg.Model, cfg.Source, cfg.Target, cfg.Audio, LanguageName)
	if err != nil {
		return nil, err
	}
	p := &Pipeline{cfg: cfg, cb: cb, profile: m.Name, model: m}
	plan := Plan{Input: input, Process: Translate(t, m.Name, cfg.Source, cfg.Target), Reconnect: true}
	if cfg.Audio {
		plan.Outputs = append(plan.Outputs, playback)
	}
	if cfg.Captions {
		plan.Outputs = append(plan.Outputs, Captions("", func(c contract.Caption) {
			if cb.Caption != nil {
				cb.Caption(Caption{Kind: cfg.Kind, Caption: c})
			}
		}))
	}
	if cfg.Kind == Speak && cb.TalkTo != nil {
		// 只有显式 AddPeer 的接收方会得到帧。有本机结果时共用字幕。
		// 仅给节点用时，peers.go 把输入交给每路自己的本机模型。
		want := routing.Captions
		if !local {
			spec, err := specOf(t, m.Name, false)
			if err != nil {
				return nil, err
			}
			plan.Process, plan.Reconnect, want = Direct(spec.AudioIn.Rate), false, routing.Voice
		}
		plan.Outputs = append(plan.Outputs, To(want, SinkFunc(func(_ context.Context, f contract.Frame) error {
			p.fanout(f)
			return nil
		})))
	}
	return p.start(context.Background(), plan)
}

func (p *Pipeline) status(state string, detail string) {
	p.mu.Lock()
	p.state, p.detail = state, detail
	p.mu.Unlock()
	p.emit()
}

// emit 报当前状态（流水线本身 + 配对节点那几路）。
func (p *Pipeline) emit() {
	if p.cb.Status == nil {
		return
	}
	p.mu.Lock()
	st := Status{Kind: p.cfg.Kind, State: p.state, Detail: p.detail}
	if p.model.Name != "" && p.Local() {
		st.Model = &ModelRef{Channel: p.model.Channel, Title: p.model.Title}
	}
	for _, o := range p.peers {
		st.Peers = append(st.Peers, o.st)
	}
	p.mu.Unlock()
	slices.SortFunc(st.Peers, func(a, b PeerStatus) int { return strings.Compare(a.Name, b.Name) })
	p.cb.Status(st)
}
