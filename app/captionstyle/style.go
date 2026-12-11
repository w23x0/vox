// Package captionstyle 定义字幕的样式数据：一份与承载方无关的 JSON，分两半——
//
//   - 外观：文字、底板、描边/阴影、边距、强调色、整体透明度；
//   - 显示行为：画面上分几个区域（Zone），每个区域放哪几路、原文译文怎么摆、按句块还是连续滚动；
//     以及动态（Motion）：突发吐字怎么放出、新字怎么出现、改口怎么过渡、旧句怎么上移、怎么退场。
//
// 显示行为没有「唯一正确」的取法，适合哪种由使用场景决定（第 3 层的事）。所以这里提供底层的全部可调项，
// 再给一组常用预设（presets.go）：用户选一个预设起步，再逐项微调。悬浮窗、观看平台（以后还有 OBS 字幕页）
// 用同一个显示引擎（app/frontend/src/caption）按这份数据画，含义在各出口一致。
//
// 尺寸单位是 CSS 像素（另有注明的除外），颜色是 "#RRGGBB"，透明度单独一个 0–1 的字段。
// 路（stream）的名字来自字幕数据（app/captionfeed）：App 里是 "listen"（程序声音）、"speak"（麦克风）。
package captionstyle

import (
	"maps"
	"regexp"
	"slices"
)

// Version 是当前样式格式的版本号。格式有不兼容的变化时加一，读到旧版本的承载方据此迁移。
// 2：显示行为改成 Zones + Motion，去掉 v1 的 alignment / maxWidth / maxCues / showOriginal / fadeIn / fadeOut / incremental / hideAfter。
const Version = 2

// Style 是一份完整的字幕样式。用 Default() 起步，用 Normalize() 兜住外部输入。
type Style struct {
	Version int    `json:"version"` // 样式格式版本，当前为 2
	Preset  string `json:"preset"`  // 显示行为从哪个预设起步（只作记录，微调后保留；空 = 自定义）

	// —— 外观 ——
	MarginH     int     `json:"marginH"`     // 左右边距（区域水平靠左/靠右时离边的距离）
	MarginV     int     `json:"marginV"`     // 上下边距（区域没写 offset 时离顶/底边的距离）
	LineHeight  float64 `json:"lineHeight"`  // 行高，字号的倍数
	Translation Text    `json:"translation"` // 译文（主字幕）
	Original    Text    `json:"original"`    // 原文（副字幕）
	Window      Window  `json:"window"`      // 底板
	Edge        Edge    `json:"edge"`        // 边缘效果（描边 / 阴影，单选）
	Accent      string  `json:"accent"`      // 强调色：新字发光、定稿闪亮
	Opacity     float64 `json:"opacity"`     // 整体不透明度 0.05–1

	// —— 显示行为 ——
	Zones  []Zone `json:"zones"`  // 画面上的区域，至少一个
	Motion Motion `json:"motion"` // 动态
}

// Text 是一种文字的外观。
type Text struct {
	FontFamily string  `json:"fontFamily"` // 字体族（CSS font-family 写法，可写多个备选）
	FontSize   int     `json:"fontSize"`   // 字号
	Color      string  `json:"color"`      // 文字颜色
	Opacity    float64 `json:"opacity"`    // 文字不透明度 0–1
	Weight     int     `json:"weight"`     // 字重 100–900
}

// Window 是包住字幕的底板（句块模式下包住整块，气泡模式下每句一个）。
type Window struct {
	Color   string  `json:"color"`   // 底板颜色
	Opacity float64 `json:"opacity"` // 底板不透明度 0–1，0 = 没有底板
	Radius  int     `json:"radius"`  // 圆角半径，0 = 直角
	Padding int     `json:"padding"` // 底板内边距
}

// Edge 是文字边缘效果，压在花哨画面上时靠它保证可读。
type Edge struct {
	Type    string  `json:"type"`    // "none" | "outline" 描边 | "dropShadow" 投影
	Color   string  `json:"color"`   // 边缘颜色
	Opacity float64 `json:"opacity"` // 边缘不透明度 0–1
	Size    float64 `json:"size"`    // 描边粗细，或投影的偏移与模糊半径
}

// Zone 是画面上的一个字幕区域。多个区域可以分别放不同的路、或同一路的原文和译文。
type Zone struct {
	Streams []string `json:"streams,omitempty"` // 只放这几路；空 = 全部
	Show    string   `json:"show"`              // "both" 原文+译文 | "target" 只有译文 | "source" 只有原文
	Arrange string   `json:"arrange"`           // show=both 时："stack" 原文在上 | "under" 原文在下 | "columns" 左右两栏（原文左）
	Unit    string   `json:"unit"`              // "cues" 句块叠放 | "page" 一次一句（翻页）| "roll" 连成段落在固定行数里上滚 | "ticker" 单行横向滚动
	Max     int      `json:"max"`               // cues：最多同时几句
	Lines   int      `json:"lines"`             // roll：固定几行
	V       string   `json:"v"`                 // 竖直位置："top" | "middle" | "bottom"
	H       string   `json:"h"`                 // 水平位置："left" | "center" | "right"
	Offset  int      `json:"offset"`            // 离 v 所指那条边的距离；0 = 用 marginV（middle 时忽略）
	Width   int      `json:"width"`             // 区域宽度，占画面宽度的百分比 1–100
	Scale   float64  `json:"scale"`             // 字号倍数（相对 translation/original 的字号）
	Bubbles bool     `json:"bubbles"`           // cues：每句一个气泡，取代整块底板

	Sides  map[string]string `json:"sides,omitempty"`  // 气泡按路靠左/靠右，如 {"listen":"left","speak":"right"}
	Labels map[string]string `json:"labels,omitempty"` // 按路加在句首的标签，如 {"speak":"我："}
	Tints  map[string]string `json:"tints,omitempty"`  // 按路给文字染色（同时用作标签颜色），如 {"speak":"#9fd3ff"}

	Pace   *Pace  `json:"pace,omitempty"`   // 覆盖 Motion.Pace（比如原文字到就出、译文攒到标点）
	Reveal string `json:"reveal,omitempty"` // 覆盖 Motion.Reveal；空 = 跟随
}

// Motion 是动态：同一份录制/实时数据，怎么一步步变成画面。
type Motion struct {
	Pace     Pace   `json:"pace"`     // 突发吐字怎么放出
	Reveal   string `json:"reveal"`   // 新字怎么出现："instant" | "type" 打字机+光标 | "fade" | "rise" 上浮淡入 | "blur" 模糊→清晰 | "glow" 强调色褪成原色
	RevealMs int    `json:"revealMs"` // 新字入场动画时长（毫秒）
	Revise   string `json:"revise"`   // 改口过渡："none" | "dim" 未定稿灰显 | "confirm" 未定稿斜体淡显、定稿闪一下 | "strike" 改写时旧尾巴划掉淡出
	Lift     string `json:"lift"`     // 新句把旧句往上推时："jump" 瞬移 | "slide" 平滑移动（连续滚动模式下即平滑滚动）
	LiftMs   int    `json:"liftMs"`   // 平滑移动时长（毫秒）
	Exit     Exit   `json:"exit"`     // 退场
}

// Pace 是吐字节奏：把「字到达的时刻」变成「字放出来显示的时刻」。
type Pace struct {
	Mode   string  `json:"mode"`   // "raw" 到了就显示 | "smooth" 匀速放出 | "delay" 固定延迟后匀速 | "chunk" 攒到标点整段放出 | "sentence" 整句定稿才放出
	CPS    float64 `json:"cps"`    // smooth / delay：每秒放出多少「汉字当量」（拉丁字母约 0.4 个）
	MaxLag int     `json:"maxLag"` // smooth：落后到达时刻超过这么多毫秒就追上
	Delay  int     `json:"delay"`  // delay：固定延迟毫秒数
}

// Exit 是退场方式。
type Exit struct {
	Style string  `json:"style"` // "fade" 淡出 | "slideUp" 上滑淡出 | "age" 越旧越小越淡 | "cut" 直接消失
	Hold  float64 `json:"hold"`  // 说完后停留多少秒再退场；连续滚动模式下＝停顿多久整段退场。0 = 不按时间退场
	Ms    int     `json:"ms"`    // 退场动画时长（毫秒）
}

// 各枚举字段允许的取值，第一个是缺省值。前端控件也按这些取值做选项。
var (
	Shows    = []string{"both", "target", "source"}
	Arranges = []string{"stack", "under", "columns"}
	Units    = []string{"cues", "page", "roll", "ticker"}
	Vs       = []string{"bottom", "top", "middle"}
	Hs       = []string{"center", "left", "right"}
	Paces    = []string{"raw", "smooth", "delay", "chunk", "sentence"}
	Reveals  = []string{"instant", "type", "fade", "rise", "blur", "glow"}
	Revises  = []string{"none", "dim", "confirm", "strike"}
	Lifts    = []string{"jump", "slide"}
	Exits    = []string{"fade", "slideUp", "age", "cut"}
	Edges    = []string{"none", "outline", "dropShadow"}
)

// Default 返回默认样式：干净好读的外观，加默认预设的显示行为（已校正，各字段都是规范值）。
func Default() Style { return look().WithPreset(DefaultPreset).Normalize() }

// look 是默认外观（不含显示行为），也是 Normalize 换回缺省值时的依据。
func look() Style {
	return Style{
		Version: Version,
		MarginH: 48, MarginV: 48, LineHeight: 1.35,
		Translation: Text{FontFamily: "sans-serif", FontSize: 32, Color: "#ffffff", Opacity: 1, Weight: 600},
		Original:    Text{FontFamily: "sans-serif", FontSize: 22, Color: "#d4d4d8", Opacity: 1, Weight: 400},
		Window:      Window{Color: "#000000", Opacity: 0.55, Radius: 10, Padding: 12},
		Edge:        Edge{Type: "dropShadow", Color: "#000000", Opacity: 0.8, Size: 2},
		Accent:      "#ffd166",
		Opacity:     1,
	}
}

// WithPreset 换上某个预设的显示行为，外观（字体、颜色、底板……）保持不变。找不到预设时原样返回。
func (s Style) WithPreset(id string) Style {
	for _, p := range Presets() {
		if p.ID == id {
			s.Preset, s.Zones, s.Motion = p.ID, p.Zones, p.Motion
			return s
		}
	}
	return s
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Normalize 把越界或非法的字段改回合法值（夹到范围内，或换成默认值），返回结果。
// 样式来自前端存储、命令行文件或外部承载方，不能假定它合法。
// 没有任何内容（零值）时返回默认样式；版本低于 2（旧格式，没有显示行为）时保留外观、换上默认预设的显示行为。
func (s Style) Normalize() Style {
	d := look()
	if s.Version == 0 && len(s.Zones) == 0 && s.Translation == (Text{}) {
		return d.WithPreset(DefaultPreset).Normalize()
	}
	if s.Version < 2 || len(s.Zones) == 0 {
		s = s.WithPreset(DefaultPreset)
	}
	s.Version = Version
	s.MarginH = clamp(s.MarginH, 0, 2000)
	s.MarginV = clamp(s.MarginV, 0, 2000)
	s.LineHeight = clamp(or(s.LineHeight, d.LineHeight), 0.8, 3)
	s.Translation = s.Translation.normalize(d.Translation)
	s.Original = s.Original.normalize(d.Original)
	s.Window.Color = color(s.Window.Color, d.Window.Color)
	s.Window.Opacity = clamp(s.Window.Opacity, 0, 1)
	s.Window.Radius = clamp(s.Window.Radius, 0, 200)
	s.Window.Padding = clamp(s.Window.Padding, 0, 200)
	s.Edge.Type = oneOf(s.Edge.Type, Edges)
	s.Edge.Color = color(s.Edge.Color, d.Edge.Color)
	s.Edge.Opacity = clamp(s.Edge.Opacity, 0, 1)
	s.Edge.Size = clamp(s.Edge.Size, 0, 20)
	s.Accent = color(s.Accent, d.Accent)
	s.Opacity = clamp(or(s.Opacity, d.Opacity), 0.05, 1) // 0 当作缺省：全透明等于没有字幕

	if len(s.Zones) > 8 {
		s.Zones = s.Zones[:8]
	}
	zones := make([]Zone, len(s.Zones))
	for i, z := range s.Zones {
		zones[i] = z.normalize()
	}
	s.Zones = zones
	s.Motion = s.Motion.normalize()
	return s
}

func (z Zone) normalize() Zone {
	z.Streams = slices.Clone(z.Streams)
	z.Show = oneOf(z.Show, Shows)
	z.Arrange = oneOf(z.Arrange, Arranges)
	z.Unit = oneOf(z.Unit, Units)
	z.Max = clamp(or(z.Max, 2), 1, 20)
	z.Lines = clamp(or(z.Lines, 2), 1, 10)
	z.V = oneOf(z.V, Vs)
	z.H = oneOf(z.H, Hs)
	z.Offset = clamp(z.Offset, 0, 2000)
	z.Width = clamp(or(z.Width, 80), 1, 100)
	z.Scale = clamp(or(z.Scale, 1), 0.2, 5)
	z.Sides = cleanMap(z.Sides, func(v string) bool { return v == "left" || v == "right" })
	z.Labels = cleanMap(z.Labels, func(v string) bool { return len(v) <= 32 })
	z.Tints = cleanMap(z.Tints, hexColor.MatchString)
	if z.Pace != nil {
		p := z.Pace.normalize()
		z.Pace = &p
	}
	if z.Reveal != "" {
		z.Reveal = oneOf(z.Reveal, Reveals)
	}
	return z
}

func (m Motion) normalize() Motion {
	m.Pace = m.Pace.normalize()
	m.Reveal = oneOf(m.Reveal, Reveals)
	m.RevealMs = clamp(m.RevealMs, 0, 10000)
	m.Revise = oneOf(m.Revise, Revises)
	m.Lift = oneOf(m.Lift, Lifts)
	m.LiftMs = clamp(m.LiftMs, 0, 10000)
	m.Exit.Style = oneOf(m.Exit.Style, Exits)
	m.Exit.Hold = clamp(m.Exit.Hold, 0, 3600)
	m.Exit.Ms = clamp(m.Exit.Ms, 0, 10000)
	return m
}

func (p Pace) normalize() Pace {
	p.Mode = oneOf(p.Mode, Paces)
	p.CPS = clamp(or(p.CPS, 12), 1, 100)
	p.MaxLag = clamp(or(p.MaxLag, 1500), 100, 30000)
	p.Delay = clamp(p.Delay, 0, 30000)
	return p
}

func (t Text) normalize(d Text) Text {
	if t.FontFamily == "" {
		t.FontFamily = d.FontFamily
	}
	t.FontSize = clamp(or(t.FontSize, d.FontSize), 8, 300)
	t.Color = color(t.Color, d.Color)
	t.Opacity = clamp(t.Opacity, 0, 1)
	t.Weight = clamp(or(t.Weight, d.Weight), 100, 900) / 100 * 100
	return t
}

// cleanMap 复制一份、丢掉空键和不合格的值；结果为空时返回 nil（JSON 里省略）。
func cleanMap(m map[string]string, ok func(string) bool) map[string]string {
	out := maps.Clone(m)
	maps.DeleteFunc(out, func(k, v string) bool { return k == "" || !ok(v) })
	if len(out) == 0 {
		return nil
	}
	return out
}

// oneOf 不在允许取值里就换成第一个（缺省值）。
func oneOf(v string, allowed []string) string {
	if slices.Contains(allowed, v) {
		return v
	}
	return allowed[0]
}

func color(v, def string) string {
	if hexColor.MatchString(v) {
		return v
	}
	return def
}

func or[T int | float64](v, def T) T {
	if v == 0 {
		return def
	}
	return v
}

func clamp[T int | float64](v, lo, hi T) T { return min(max(v, lo), hi) }
