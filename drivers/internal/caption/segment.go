// Package caption 把上游「只追加的文本增量」整理成 contract.Caption 快照。
//
// 有些上游（OpenAI 实时翻译、Gemini Live 的转写）只给一串追加的文本片段，没有句子 ID、
// 也没有「这句说完了」的事件。契约要的是「同一 ID 的快照不断覆盖，最后一条 final」，
// 所以 driver 得自己定句子边界。ROADMAP 定过：模型分句归上游（driver）管，显示层不管。
//
// 边界有三种来源：
//   - 句末标点（Split 打开时）：中日文 。！？ 遇到下一个非收尾字符就收句；
//     英文 . ! ? 后面跟空白才收句（避免 3.5 这类误切；「e.g. 」这种缩写后跟空格仍会被切开，不做缩写表）；
//     收尾引号、括号跟着前一句走。
//   - driver 知道的硬边界（如 Gemini 的 turnComplete）：调 Break。
//   - 静默：driver 在一段时间没有新增量时调 Break，让最后一句也能定稿（VRChat 只发定稿译文）。
package caption

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/w23x0/Vox/contract"
)

// Segmenter 是一路字幕（原文或译文）的分句器。零值不可用，用 New。不并发安全。
type Segmenter struct {
	role   string
	prefix string
	split  bool

	n       int
	cur     strings.Builder
	pending int // 0 无；1 中日文句末标点；2 英文句末标点（等空白确认）

	// Ref 非 nil 时，每条快照的 Ref 取它的返回值（如译文对应的原文句子 ID）。
	Ref func() string
}

// New 建一个分句器。prefix 用来拼句子 ID（prefix-1、prefix-2……），同一会话里各路要不同。
// split = false 时只在 Break 处分句（适合对话：一轮回答一条字幕）。
func New(role, prefix string, split bool) *Segmenter {
	return &Segmenter{role: role, prefix: prefix, split: split}
}

// ID 返回当前（或下一句）的句子 ID。
func (s *Segmenter) ID() string { return s.prefix + "-" + strconv.Itoa(s.n+1) }

// Active 报告当前有没有未定稿的句子。
func (s *Segmenter) Active() bool { return s.cur.Len() > 0 }

// Append 追加一段增量，返回要发出的快照：先是这段增量里收掉的句子（final），最后是进行中的句子（非 final）。
func (s *Segmenter) Append(delta string) []contract.Caption {
	var out []contract.Caption
	changed := false
	for _, r := range delta {
		if s.pending != 0 {
			switch {
			case isCloser(r):
				s.cur.WriteRune(r)
				changed = true
				continue
			case unicode.IsSpace(r):
				out = append(out, s.finish())
				changed = false
				continue
			case s.pending == 1:
				out = append(out, s.finish())
				changed = false
			default: // 英文句点后面紧跟非空白：不是句末（3.5）
				s.pending = 0
			}
		}
		if s.cur.Len() == 0 && unicode.IsSpace(r) {
			continue // 句首空白不要（OpenAI 的增量常以空格开头）
		}
		s.cur.WriteRune(r)
		changed = true
		if s.split {
			switch r {
			case '。', '！', '？', '…':
				s.pending = 1
			case '.', '!', '?':
				s.pending = 2
			}
		}
	}
	if changed && s.cur.Len() > 0 {
		out = append(out, s.snapshot(false))
	}
	return out
}

// Break 在硬边界处收掉当前句子。没有进行中的句子时返回 nil。
func (s *Segmenter) Break() []contract.Caption {
	if s.cur.Len() == 0 {
		s.pending = 0
		return nil
	}
	return []contract.Caption{s.finish()}
}

// Replace 用上游给的定稿全文收掉当前句子（如 OpenAI 的 *.done 带 transcript）。
// text 为空时退化为 Break。
func (s *Segmenter) Replace(text string) []contract.Caption {
	text = strings.TrimSpace(text)
	if text == "" {
		return s.Break()
	}
	s.cur.Reset()
	s.cur.WriteString(text)
	return []contract.Caption{s.finish()}
}

func (s *Segmenter) finish() contract.Caption {
	c := s.snapshot(true)
	s.cur.Reset()
	s.pending = 0
	s.n++
	return c
}

func (s *Segmenter) snapshot(final bool) contract.Caption {
	text := s.cur.String()
	if final {
		text = strings.TrimRightFunc(text, unicode.IsSpace)
	}
	c := contract.Caption{Role: s.role, ID: s.ID(), Text: text, Final: final}
	if s.Ref != nil {
		c.Ref = s.Ref()
	}
	return c
}

// isCloser：句末标点后面的收尾符号，归前一句。
func isCloser(r rune) bool {
	switch r {
	case '」', '』', '”', '’', '"', '\'', ')', '）', '】', '》', '〉', ']':
		return true
	}
	return false
}
