// Package echo 是回环 driver：输入什么原样输出什么（包括控制帧），
// 只用于手工冒烟验证"网关 → 引擎 → driver → hub → 网关"整条链路。
//
// 配置可选：{"audio":{"codec":"pcm16","rate":16000,"channels":1}} 让它声明 Spec，
// 假装成一个要 16 kHz 输入、出 16 kHz 音频的模型——用来验证网关的转码与重采样。
// 不给配置时不声明能力（和以前一样）。
//
// 验证计费链路用的两个可选项（不模拟任何厂商，用量是配置里写死的数，不是测出来的）：
//
//	{"upstream":"alibaba-cn/qwen-flash"}   在 Spec 里声明背后的模型，内核据此查价
//	{"usage":{"input_tokens":10,…}}         每次调用结束时（含出错、被取消）原样上报这份用量
//
// 验证选路用：{"delay_ms":300} 让每次调用的第一帧输出晚这么久才发（假装是一条慢路）。
// {"ready":true} 让 Duplex 调用一开始先发一个 CtlReady（像实时模型握手完成那样），配合 delay_ms 假装握手要这么久；
// 不说话也有第一帧输出，测速探测（开会话等上游就绪）才测得出来。
//
// 验证短期令牌交接用（见 contract/token.go，token.go）：echo 的每个模型都能「签」一张假令牌，
// 拿到令牌的一方用它打开一个同样的 echo。不连任何厂商，只证明令牌经节点连接交过去、用上了。
//
// 验证识别链路用：{"asr":true} 让它扮成一个识别模型（只收音频、不出音频，默认 16 kHz 单声道 PCM16，可用 audio 改）。
// 它不识别任何东西，输出的「文字」只是收到的音频时长，让兼容接口的转写入口能端到端跑通：
// Unary 在输入关闭后出一个文本帧 "audio 1.5s" + turn_end；Duplex 每收到一帧音频，就在这一句的原文字幕快照后面
// 追加「到目前为止这句的时长」（"0.2s 0.4s …"，只追加，和真识别模型的快照一样能算出增量），每满 1 秒定稿一句，
// 输入关闭时把没满 1 秒的尾巴也定稿。
//
// 验证合成语音、生成图片两个兼容入口用：{"tts":true}、{"image":true}，见 media.go。
//
// 声明了能力的几种模式都在 Spec.Description 里写一句自己是什么（echo 没有已知模型表，描述写死在这里）。
//
// 轮次结束（contract.CtlTurnEnd）：
//
//   - Unary / ServerStream：输入里的文本（纯文本帧、消息帧里的文字）按顺序回成纯文本增量——这样兼容接口
//     （/v1/chat/completions 等）真能拿到「回答」；输入关闭后发一个 turn_end。调用参数里给了
//     {"max_tokens":N} 时，回送的文本截到 N 个字符（echo 没有分词器，一个字符算一个 token），
//     turn_end 的原因是 length，否则是 stop。
//   - Duplex：逐帧原样回送；每回送完一个纯文本帧（契约里一个纯文本帧 = 用户说的一句话）发一个 stop，
//     回送 CtlInterrupt 之后发一个 interrupted。音频没有断句信息，不发——网关对音频退回自己的兜底判断。
package echo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
)

func init() { contract.Register("echo", Driver{}) }

// Driver 的配置见包注释。
type Driver struct{}

type config struct {
	Audio    *contract.AudioFormat `json:"audio,omitempty"`
	Upstream string                `json:"upstream,omitempty"`
	Usage    *contract.Usage       `json:"usage,omitempty"`
	DelayMS  int                   `json:"delay_ms,omitempty"`
	ASR      bool                  `json:"asr,omitempty"`
	TTS      bool                  `json:"tts,omitempty"`
	Image    bool                  `json:"image,omitempty"`
	Ready    bool                  `json:"ready,omitempty"`
}

// 各模式的描述（Spec.Description）。
const (
	descEcho  = "回环测试模型：输入什么原样回出什么，不连任何厂商，不需要密钥。"
	descASR   = "回环测试用的假识别模型：只收音频，「识别结果」是收到的音频时长，不需要密钥。"
	descTTS   = "回环测试用的假合成语音模型：收文字，每个字出 20 ms 的 440 Hz 提示音，不需要密钥。"
	descImage = "回环测试用的假生图模型：收文字提示，出纯色图片（颜色由提示词决定），不需要密钥。"
)

func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("echo: config: %w", err)
		}
	}
	if c.DelayMS < 0 {
		return nil, fmt.Errorf("echo: delay_ms must be >= 0")
	}
	return open(c)
}

func open(c config) (contract.Model, error) {
	m := model{usage: c.Usage, delay: time.Duration(c.DelayMS) * time.Millisecond, ready: c.Ready, cfg: c}
	if n := btoi(c.ASR) + btoi(c.TTS) + btoi(c.Image); n > 1 {
		return nil, fmt.Errorf("echo: asr, tts and image are exclusive")
	}
	switch {
	case c.TTS:
		out := contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 24000, Channels: 1}
		if c.Audio != nil {
			out = *c.Audio
		}
		if out.Codec != contract.CodecPCM16 || out.Rate <= 0 || out.Channels != 1 {
			return nil, fmt.Errorf("echo: tts needs mono pcm16 audio with a rate")
		}
		return ttsModel{model: m, spec: contract.Spec{
			Modes: []contract.Mode{contract.Unary, contract.ServerStream}, Description: descTTS,
			Input: []contract.Kind{contract.KindText}, Output: []contract.Kind{contract.KindAudio},
			AudioOut: &out, Upstream: c.Upstream,
		}}, nil
	case c.Image:
		if c.Audio != nil {
			return nil, fmt.Errorf("echo: image does not take an audio format")
		}
		return imageModel{model: m, spec: contract.Spec{
			Modes: []contract.Mode{contract.Unary}, Description: descImage,
			Input: []contract.Kind{contract.KindText}, Output: []contract.Kind{contract.KindImage}, Upstream: c.Upstream,
		}}, nil
	}
	if c.ASR {
		in := contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}
		if c.Audio != nil {
			in = *c.Audio
		}
		if in.Codec != contract.CodecPCM16 || in.Rate <= 0 || in.Channels != 1 {
			return nil, fmt.Errorf("echo: asr needs mono pcm16 audio with a rate")
		}
		return asrModel{model: m, spec: contract.Spec{
			Modes: []contract.Mode{contract.Unary, contract.Duplex}, AudioIn: &in, Upstream: c.Upstream, Description: descASR,
			Input: []contract.Kind{contract.KindAudio}, Output: []contract.Kind{contract.KindText},
			// 声明成识别模型，好让按能力挑模型的地方（/v1/models 等）认得它；语种它不管，什么代码都收
			Transcribe: &contract.Transcribe{AnyLanguage: true, AutoLanguage: true},
		}}, nil
	}
	if c.Audio == nil && c.Upstream == "" {
		return m, nil
	}
	spec := contract.Spec{
		Modes:       []contract.Mode{contract.Unary, contract.ServerStream, contract.Duplex},
		Description: descEcho,
		Input:       []contract.Kind{contract.KindText},
		Output:      []contract.Kind{contract.KindText},
		Upstream:    c.Upstream,
	}
	if c.Audio != nil {
		a := *c.Audio
		spec.AudioIn, spec.AudioOut = &a, &a
		spec.Input = []contract.Kind{contract.KindAudio, contract.KindText}
		spec.Output = []contract.Kind{contract.KindAudio, contract.KindText}
	}
	return described{model: m, spec: spec}, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

type model struct {
	usage *contract.Usage // 非 nil 时每次调用结束上报一次
	delay time.Duration   // 第一帧输出前的延迟
	ready bool            // Duplex 一开始先发 CtlReady
	cfg   config          // 签假令牌时照抄能力声明（token.go）
}

// Run 支持全部三种形态：逐帧回送，直到输入关闭或 ctx 取消。轮次结束信号见包注释。
func (m model) Run(ctx context.Context, c contract.Call) error {
	if m.usage != nil {
		defer c.Report(*m.usage)
	}
	var p struct {
		MaxTokens *int `json:"max_tokens"`
	}
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("%w: echo: params: %v", contract.ErrBadInput, err)
		}
	}
	left, truncated := -1, false // 还能回送的字符数；-1 = 不限
	if p.MaxTokens != nil {
		left = max(*p.MaxTokens, 0)
	}
	delay := m.delay
	put := func(f contract.Frame) error {
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			delay = 0
		}
		return c.Out.Put(ctx, f)
	}
	if m.ready && c.Mode == contract.Duplex {
		if err := put(contract.Control(contract.CtlReady, nil)); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				if c.Mode == contract.Duplex {
					return nil
				}
				reason := contract.TurnStop
				if truncated {
					reason = contract.TurnLength
				}
				return put(contract.EndTurn(reason))
			}
			if c.Mode == contract.Duplex {
				if err := put(f); err != nil {
					return err
				}
				switch {
				case f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == ""):
					if err := put(contract.EndTurn(contract.TurnStop)); err != nil {
						return err
					}
				case f.IsControl(contract.CtlInterrupt):
					if err := put(contract.EndTurn(contract.TurnInterrupted)); err != nil {
						return err
					}
				}
				continue
			}
			if f.Kind != contract.KindText {
				if err := put(f); err != nil {
					return err
				}
				continue
			}
			text := textOf(f)
			if left >= 0 {
				if r := []rune(text); len(r) > left {
					text, truncated = string(r[:left]), true
				}
				left -= len([]rune(text))
			}
			if text != "" {
				if err := put(contract.Text(text)); err != nil {
					return err
				}
			}
		}
	}
}

// textOf 取出文本帧里的文字：纯文本帧原样，消息帧取各文本片段拼起来，字幕帧取快照全文。
func textOf(f contract.Frame) string {
	switch f.Codec {
	case contract.CodecMessage:
		var m contract.Message
		if json.Unmarshal(f.Data, &m) != nil {
			return ""
		}
		var b strings.Builder
		for _, p := range m.Content {
			b.WriteString(p.Text)
		}
		return b.String()
	case contract.CodecCaption:
		var cap contract.Caption
		_ = json.Unmarshal(f.Data, &cap)
		return cap.Text
	default:
		return string(f.Data)
	}
}

// described 是声明了能力（音频格式或上游模型）的 echo。分成两个类型，是为了让无配置的 echo 保持"能力未声明"。
type described struct {
	model
	spec contract.Spec
}

func (d described) Spec() contract.Spec { return d.spec }

// asrModel 是 {"asr":true} 的 echo：把音频时长当「识别结果」，见包注释。
type asrModel struct {
	model
	spec contract.Spec
}

func (a asrModel) Spec() contract.Spec { return a.spec }

func (a asrModel) Run(ctx context.Context, c contract.Call) error {
	if a.usage != nil {
		defer c.Report(*a.usage)
	}
	if c.Mode != contract.Unary && c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	bytesPerSec := float64(a.spec.AudioIn.Rate * 2)
	var total, sentence float64 // 秒
	var text string             // 这一句的快照
	n := 0
	caption := func(final bool) error {
		b, _ := json.Marshal(contract.Caption{Role: contract.CaptionSource, ID: fmt.Sprintf("s%d", n), Text: text, Final: final})
		return c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				if c.Mode == contract.Unary {
					if err := c.Out.Put(ctx, contract.Text(fmt.Sprintf("audio %.1fs", total))); err != nil {
						return err
					}
					return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
				}
				if sentence > 0 {
					return caption(true)
				}
				return nil
			}
			switch {
			case f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16:
			case f.Kind == contract.KindControl:
				continue
			default:
				return fmt.Errorf("%w: echo: asr takes pcm16 audio only, got %s/%s", contract.ErrBadInput, f.Kind, f.Codec)
			}
			d := float64(len(f.Data)) / bytesPerSec
			total += d
			sentence += d
			if c.Mode != contract.Duplex {
				continue
			}
			if text != "" {
				text += " "
			}
			text += fmt.Sprintf("%.1fs", sentence)
			final := sentence >= 1-1e-9
			if err := caption(final); err != nil {
				return err
			}
			if final {
				n++
				sentence, text = 0, ""
			}
		}
	}
}
