// Package plugin 定义桌面插件的清单和进程间的 JSON 行。插件只看得到自己声明的
// 输入、输出和获准的内容，协议里没有查找或调用其他插件的操作。
package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

const (
	Version = 1
	MaxLine = 2 << 20
	Local   = "local"
	Private = "private"
	Public  = "public"
)

type Manifest struct {
	Version     int       `json:"version"`
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Entry       string    `json:"entry,omitempty"`
	Inputs      []Port    `json:"inputs,omitempty"`
	Outputs     []Port    `json:"outputs,omitempty"`
	Settings    []Setting `json:"settings,omitempty"`
	Views       []View    `json:"views,omitempty"`
}

// Port 中输入的 Received 表示内容来自外部。输出的 Scope 决定是否受统一暂停控制。
// Kind 限定信息类型，空 Language 允许插件在打开流或提出订阅时指定语言。
type Port struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Language string `json:"language,omitempty"`
	Rate     int    `json:"rate,omitempty"` // 仅声音端口可固定采样率，省略时由具体实例指定
	Received bool   `json:"received,omitempty"`
	Scope    string `json:"scope,omitempty"`
}
type Setting struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Kind    string `json:"kind,omitempty"` // 空是一行文字，language 由 Vox 画成语言选择，值是语种代码，model 让用户从 Models 里选
	Hint    string `json:"hint,omitempty"`
	Default string `json:"default,omitempty"`
	// Required 表示不填就用不了。没填时 Vox 不启动插件，由界面在用户点开始时要。
	Required bool `json:"required,omitempty"`
	// Models 只给 model 用：插件支持的模型名，第一个是缺省。
	Models []string `json:"models,omitempty"`
}

// Initial 是用户还没设置时的值。
func (s Setting) Initial() string {
	if s.Kind == "model" {
		return s.Models[0]
	}
	return s.Default
}

// Missing 找出第一项必填却还空着的设置，都填了就返回空。
func (m Manifest) Missing(values map[string]string) string {
	for _, s := range m.Settings {
		if s.Required && strings.TrimSpace(values[s.ID]) == "" {
			return s.Label
		}
	}
	return ""
}

// Accepts 报告 v 是不是这一项能存的值。
func (s Setting) Accepts(v string) bool {
	switch s.Kind {
	case "language":
		return Language(v)
	case "model":
		return slices.Contains(s.Models, v)
	}
	return Label(v, 4096)
}

func (s Setting) valid() bool {
	if !ID(s.ID) || !Label(s.Label, 120) || strings.TrimSpace(s.Label) == "" || !Label(s.Hint, 300) {
		return false
	}
	if s.Kind == "model" {
		// 缺省就是列在第一个的，不再另写 default。
		seen := map[string]bool{}
		for _, m := range s.Models {
			if strings.TrimSpace(m) != m || m == "" || !Label(m, 200) || seen[m] {
				return false
			}
			seen[m] = true
		}
		return len(s.Models) > 0 && len(s.Models) <= 32 && s.Default == ""
	}
	return (s.Kind == "" || s.Kind == "language") && len(s.Models) == 0 && s.Accepts(s.Default)
}

// Message 的方向由 Op 约定。Open/Data/Close 由进程提交，Stream 是进程内
// 单调递增的流编号。Vox 向进程交付时另编流号，永不传来源插件的标识。
type Message struct {
	UsePersonalLanguage bool              `json:"usePersonalLanguage,omitempty"` // 仅 subscribe 可请求按本机个人目标语种处理
	Model               string            `json:"model,omitempty"`               // 仅 subscribe：来源是声音而插件要译文或译音时，用哪个模型翻
	Port                string            `json:"port,omitempty"`                // 可用同一声明开多路，ID 标识实例
	Op                  string            `json:"op"`
	ID                  string            `json:"id,omitempty"`
	Stream              uint64            `json:"stream,omitempty"`
	Language            string            `json:"language,omitempty"`
	Session             string            `json:"session,omitempty"`
	Source              string            `json:"source,omitempty"`
	Speaker             string            `json:"speaker,omitempty"`
	Track               string            `json:"track,omitempty"`
	Utterance           string            `json:"utterance,omitempty"`
	Rate                int               `json:"rate,omitempty"`
	Elapsed             *routing.Timing   `json:"elapsed,omitempty"` // 仅 open 可报告到达本机前的耗时
	Target              string            `json:"target,omitempty"`
	Value               json.RawMessage   `json:"value,omitempty"`
	Settings            map[string]string `json:"settings,omitempty"`
	Paused              bool              `json:"paused,omitempty"`
	Status              string            `json:"status,omitempty"`
	Negotiation         string            `json:"negotiation,omitempty"`
	Revision            uint64            `json:"revision,omitempty"`
	Choice              string            `json:"choice,omitempty"`
	Call                uint64            `json:"call,omitempty"`    // 插件调用宿主的编号，宿主的 result 带同一个
	Method              string            `json:"method,omitempty"`  // 调用的方法，如 model.open
	Error               string            `json:"error,omitempty"`   // 宿主回复的失败原因
	Code                string            `json:"code,omitempty"`    // 模型服务商报错的分类，如 auth、rate_limit，见 contract.ErrorClass
	Pressed             bool              `json:"pressed,omitempty"` // 全局热键事件：按下 / 松开
}

// Candidates 是宿主对一次协商订阅给出的匿名候选。没有处理选项时只允许
// 原样交付，用 Input 作为 Choice。其他情况只能选择列出的完整处理之一。
type Candidates = routing.LocalCandidates
type Option = routing.LocalOption

// View 声明一个本机视图。HTML、CSS、Script 是插件目录内的文件，有 HTML 时由 Vox 窗口装载成
// 插件自己的页面，布局和交互都归插件。没有 HTML 时只提供数据。
// Accepts 限制可授权的流类型，视图本身不授予收发权限。
type View struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	HTML    string   `json:"html,omitempty"`
	CSS     string   `json:"css,omitempty"`
	Script  string   `json:"script,omitempty"`
	Accepts []string `json:"accepts,omitempty"`
}

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$`)
var langPattern = regexp.MustCompile(`^[a-z]{2,8}(-[a-z0-9]{1,8})*$`)

func ID(s string) bool       { return idPattern.MatchString(s) }
func Language(s string) bool { return s == "" || len(s) <= 35 && langPattern.MatchString(s) }
func Label(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control)
	}) < 0
}

func Decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if !utf8.Valid(b) || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("JSON 格式或字段不符合插件协议")
	}
	return nil
}

func Kind(s string) routing.Content {
	switch s {
	case "text":
		return routing.Text
	case "captions":
		return routing.Captions
	case "image":
		return routing.Image
	case "voice":
		return routing.Voice
	}
	return 0
}

// KindName 返回插件端口使用的信息类型。没有对应端口的类型返回空串。
func KindName(k routing.Content) string {
	switch k {
	case routing.Text:
		return "text"
	case routing.Captions:
		return "captions"
	case routing.Image:
		return "image"
	case routing.Voice:
		return "voice"
	}
	return ""
}

// ValidRate 校验完整输入格式。未限定声音采样率的声明要在确定输入后再检查。
func ValidRate(kind string, rate int) bool {
	if kind == "voice" {
		return rate >= 8000 && rate <= 192000
	}
	return rate == 0 && Kind(kind) != 0
}

func (m Manifest) Validate() error {
	if m.Version != Version || !ID(m.ID) || m.Entry != "" && (!ID(m.Entry) || strings.EqualFold(m.Entry, "plugin.json")) || strings.TrimSpace(m.Name) == "" || !Label(m.Name, 120) || !Label(m.Description, 800) {
		return errors.New("请检查插件版本、标识、名称和入口文件名")
	}
	if m.Entry == "" && (len(m.Views) == 0 || len(m.Inputs)+len(m.Outputs) > 0) {
		return errors.New("无入口的插件只能声明视图，进程端口需要可执行入口")
	}
	if len(m.Inputs)+len(m.Outputs) > 128 || len(m.Settings) > 32 || len(m.Views) > 12 {
		return errors.New("插件声明过多")
	}
	for i, ports := range [][]Port{m.Inputs, m.Outputs} {
		seen := map[string]bool{}
		for _, p := range ports {
			if !ID(p.ID) || seen[p.ID] || !Label(p.Name, 160) || strings.TrimSpace(p.Name) == "" || Kind(p.Kind) == 0 || !Language(p.Language) {
				return fmt.Errorf("输入或输出声明无效，检查名称、类型和语种")
			}
			if p.Rate != 0 && !ValidRate(p.Kind, p.Rate) {
				return errors.New("只有声音端口可声明 8000 到 192000 Hz 的采样率")
			}
			if i == 0 && p.Scope != "" || i == 1 && (p.Received || p.Scope != Local && p.Scope != Private && p.Scope != Public) {
				return errors.New("输入只标来源，输出必须标明 local、private 或 public")
			}
			seen[p.ID] = true
		}
	}
	seen := map[string]bool{}
	for _, s := range m.Settings {
		if !s.valid() || seen[s.ID] {
			return errors.New("插件设置声明无效")
		}
		seen[s.ID] = true
	}
	seen = map[string]bool{}
	for _, v := range m.Views {
		if !ID(v.ID) || seen[v.ID] || !Label(v.Name, 120) || strings.TrimSpace(v.Name) == "" {
			return errors.New("视图标识或名称无效")
		}
		seen[v.ID] = true
		if v.HTML == "" && v.CSS+v.Script != "" {
			return errors.New("视图的样式和脚本需要配合 html 使用")
		}
		for _, name := range []string{v.HTML, v.CSS, v.Script} {
			if name != "" && (!ID(name) || strings.EqualFold(name, "plugin.json") || strings.EqualFold(name, m.Entry)) {
				return errors.New("页面文件必须是插件目录内的独立文件")
			}
		}
		if m.Entry == "" && v.HTML == "" && len(v.Accepts) == 0 {
			return errors.New("既没有进程也没有页面的视图需要声明接收类型")
		}
		types := map[string]bool{}
		for _, kind := range v.Accepts {
			if Kind(kind) == 0 || types[kind] {
				return errors.New("视图接收类型重复或无效")
			}
			types[kind] = true
		}
	}
	return nil
}

// Frame 校验进程传入的值，并转换成底座和协作服务使用的帧。
func Frame(kind string, value json.RawMessage) (contract.Frame, error) {
	var f contract.Frame
	switch kind {
	case "text":
		var text string
		if Decode(value, &text) == nil && text != "" && len(text) <= 65536 {
			return contract.Text(text), nil
		}
	case "captions":
		var c contract.Caption
		if Decode(value, &c) == nil && Label(c.ID, 256) && strings.TrimSpace(c.ID) != "" && len(c.Text) <= 16384 && Label(c.Speaker, 160) && Label(c.Ref, 256) && (c.Role == contract.CaptionTarget || c.Role == contract.CaptionSource) {
			data, _ := json.Marshal(c)
			return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: data}, nil
		}
	case "voice", "image":
		if Decode(value, &f.Data) == nil && len(f.Data) > 0 && len(f.Data) <= 1<<20 {
			if kind == "image" {
				f.Kind, f.Codec = contract.KindImage, contract.CodecPNG
				return f, nil
			}
			if len(f.Data)%2 == 0 {
				f.Kind, f.Codec = contract.KindAudio, contract.CodecPCM16
				return f, nil
			}
		}
	}
	return contract.Frame{}, errors.New("插件数据与声明的信息类型不符")
}

func Value(f contract.Frame) (json.RawMessage, error) {
	switch f.Codec {
	case contract.CodecText:
		return json.Marshal(string(f.Data))
	case contract.CodecCaption:
		return json.RawMessage(f.Data), nil
	case contract.CodecPCM16, contract.CodecPNG:
		return json.Marshal(f.Data)
	}
	return nil, errors.New("插件不支持这种编码")
}
