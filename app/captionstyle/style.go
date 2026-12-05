// Package captionstyle 定义字幕外观的样式数据：一份扁平、与承载方无关的 JSON。
//
// 字段只覆盖 Vox 各显示出口都用得到的共性：排版、文字、底板、边缘效果、动态、透明度。
// 动态相关字段（淡入淡出、增量更新、自动隐藏）是占位的初版，具体取值等观看平台上挑定后再改。
//
// 尺寸单位是 CSS 像素（另有注明的除外），颜色是 "#RRGGBB"，透明度单独一个 0–1 的字段。
package captionstyle

import "regexp"

// Version 是当前样式格式的版本号。格式有不兼容的变化时加一，读到旧版本的承载方据此迁移。
const Version = 1

// Style 是一份完整的字幕样式。用 Default() 起步，用 Normalize() 兜住外部输入。
type Style struct {
	Version int `json:"version"` // 样式格式版本，当前为 1

	// —— 排版 ——
	Alignment    int     `json:"alignment"`    // 九宫格位置 1–9（按小键盘排：1 左下 2 中下 3 右下 … 7 左上 8 中上 9 右上）
	MarginH      int     `json:"marginH"`      // 左右边距
	MarginV      int     `json:"marginV"`      // 上下边距：底部对齐时离底边、顶部对齐时离顶边，居中行忽略
	MaxWidth     int     `json:"maxWidth"`     // 字幕块最大宽度，占画面宽度的百分比 1–100
	MaxCues      int     `json:"maxCues"`      // 最多同时显示最近几条字幕，旧的先退场
	LineHeight   float64 `json:"lineHeight"`   // 行高，字号的倍数
	ShowOriginal bool    `json:"showOriginal"` // 是否在译文上方显示原文（双语字幕）

	// —— 文字 ——
	Translation Text `json:"translation"` // 译文（主字幕）
	Original    Text `json:"original"`    // 原文（副字幕）

	// —— 底板 ——
	Window Window `json:"window"`

	// —— 边缘效果（描边 / 阴影，单选）——
	Edge Edge `json:"edge"`

	// —— 动态 ——
	FadeIn      int     `json:"fadeIn"`      // 淡入时长（毫秒），0 = 不过渡
	FadeOut     int     `json:"fadeOut"`     // 淡出时长（毫秒），0 = 不过渡
	Incremental string  `json:"incremental"` // 同一条字幕的文字不断变长时："replace" 直接替换 | "smooth" 新增部分淡入
	HideAfter   float64 `json:"hideAfter"`   // 一条字幕结束后停留多少秒自动隐藏，0 = 不自动隐藏

	Opacity float64 `json:"opacity"` // 整体不透明度 0.05–1，作用于整个字幕块
}

// Text 是一种文字的外观。
type Text struct {
	FontFamily string  `json:"fontFamily"` // 字体族（CSS font-family 写法，可写多个备选）
	FontSize   int     `json:"fontSize"`   // 字号
	Color      string  `json:"color"`      // 文字颜色
	Opacity    float64 `json:"opacity"`    // 文字不透明度 0–1
	Weight     int     `json:"weight"`     // 字重 100–900
}

// Window 是包住所有字幕行的底板。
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

// Default 返回默认样式：底部居中、白字、轻投影、半透明深色圆角底板，干净好读。
func Default() Style {
	return Style{
		Version:   Version,
		Alignment: 2, MarginH: 48, MarginV: 48, MaxWidth: 80, MaxCues: 2, LineHeight: 1.35,
		Translation: Text{FontFamily: "sans-serif", FontSize: 32, Color: "#ffffff", Opacity: 1, Weight: 600},
		Original:    Text{FontFamily: "sans-serif", FontSize: 18, Color: "#d4d4d8", Opacity: 1, Weight: 400},
		Window:      Window{Color: "#000000", Opacity: 0.55, Radius: 10, Padding: 12},
		Edge:        Edge{Type: "dropShadow", Color: "#000000", Opacity: 0.8, Size: 2},
		FadeIn:      200, FadeOut: 300, Incremental: "replace", HideAfter: 8,
		Opacity: 1,
	}
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Normalize 把越界或非法的字段改回合法值（夹到范围内，或换成默认值），返回结果。
// 样式来自前端存储或外部承载方，不能假定它合法。整份为零值时返回默认样式。
func (s Style) Normalize() Style {
	d := Default()
	if s == (Style{}) {
		return d
	}
	s.Version = Version
	if s.Alignment < 1 || s.Alignment > 9 {
		s.Alignment = d.Alignment
	}
	s.MarginH = clamp(s.MarginH, 0, 1000)
	s.MarginV = clamp(s.MarginV, 0, 1000)
	s.MaxWidth = clamp(or(s.MaxWidth, d.MaxWidth), 1, 100)
	s.MaxCues = clamp(or(s.MaxCues, d.MaxCues), 1, 20)
	s.LineHeight = clamp(or(s.LineHeight, d.LineHeight), 0.8, 3)
	s.Translation = s.Translation.normalize(d.Translation)
	s.Original = s.Original.normalize(d.Original)
	s.Window.Color = color(s.Window.Color, d.Window.Color)
	s.Window.Opacity = clamp(s.Window.Opacity, 0, 1)
	s.Window.Radius = clamp(s.Window.Radius, 0, 200)
	s.Window.Padding = clamp(s.Window.Padding, 0, 200)
	s.Edge.Type = oneOf(s.Edge.Type, d.Edge.Type, "none", "outline", "dropShadow")
	s.Edge.Color = color(s.Edge.Color, d.Edge.Color)
	s.Edge.Opacity = clamp(s.Edge.Opacity, 0, 1)
	s.Edge.Size = clamp(s.Edge.Size, 0, 20)
	s.FadeIn = clamp(s.FadeIn, 0, 10000)
	s.FadeOut = clamp(s.FadeOut, 0, 10000)
	s.Incremental = oneOf(s.Incremental, d.Incremental, "replace", "smooth")
	s.HideAfter = clamp(s.HideAfter, 0, 3600)
	s.Opacity = clamp(or(s.Opacity, d.Opacity), 0.05, 1) // 0 当作缺省：全透明等于没有字幕
	return s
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

func oneOf(v, def string, allowed ...string) string {
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	return def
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
