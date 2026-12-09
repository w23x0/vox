package chatbox

import (
	"strings"
	"unicode/utf8"
)

// MaxChars 是聊天框一条消息的字数上限（官方文档：「You will be limited to 144 characters for chatbox text」，
// https://docs.vrchat.com/docs/osc-as-input-controller ）。
// VRChat 是 C#/Unity，字符串长度按 UTF-16 码元算；这里也按 UTF-16 数，emoji 等 BMP 外字符算 2，只会更保守。
const MaxChars = 144

// units 返回 s 的 UTF-16 码元数。
func units(s string) int {
	n := 0
	for _, r := range s {
		n += runeUnits(r)
	}
	return n
}

func runeUnits(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// clean 把所有空白（含换行）压成一个空格并去掉首尾空白。
// 官方文档说聊天框最多显示 9 行，换行和自动折行都算；译文里的换行没有意义，压掉后只剩自动折行。
func clean(s string) string { return strings.Join(strings.Fields(s), " ") }

// 句末 / 句中标点：切分时优先在句末断，其次句中，再次空格。
const (
	sentenceEnd = ".!?。！？…"
	clauseEnd   = ",;:，、；：）)」』"
)

// split 把已 clean 过的文本切成每段不超过 limit 个 UTF-16 码元的若干段。
// 断点优先级：句末标点之后 > 句中标点之后 > 空格处；断点太靠前（不到 limit 的三分之一）就不用，直接在上限处硬切。
// 硬切只落在码点边界上，不会把一个字符（包括代理对）切成两半。
func split(s string, limit int) []string {
	var parts []string
	for units(s) > limit {
		cut := cutPoint(s, limit)
		head := strings.TrimSpace(s[:cut])
		if head != "" {
			parts = append(parts, head)
		}
		s = strings.TrimSpace(s[cut:])
	}
	if s != "" {
		parts = append(parts, s)
	}
	return parts
}

// cutPoint 返回 s 的切分字节位置（前段不超过 limit 码元）。调用方保证 units(s) > limit。
func cutPoint(s string, limit int) int {
	sentence, clause, space := -1, -1, -1
	n, hard := 0, 0
	for i, r := range s {
		n += runeUnits(r)
		if n > limit {
			break
		}
		end := i + utf8.RuneLen(r)
		hard = end
		switch {
		case strings.ContainsRune(sentenceEnd, r):
			sentence = end
		case strings.ContainsRune(clauseEnd, r):
			clause = end
		case r == ' ':
			space = i
		}
	}
	minPos := len(s[:hard]) / 3
	for _, p := range []int{sentence, clause, space} {
		if p > minPos {
			return p
		}
	}
	if hard == 0 { // limit 小于第一个字符的宽度（只在 limit=1 遇到 emoji 时）：至少切出一个字符，避免死循环
		_, w := utf8.DecodeRuneInString(s)
		return w
	}
	return hard
}

// join 把两段接成一条消息：前一段以全角标点结尾时直接相接（中日文），否则加一个空格。
func join(a, b string) string {
	if a == "" {
		return b
	}
	r, _ := utf8.DecodeLastRuneInString(a)
	if strings.ContainsRune("。！？…，、；：）」』", r) {
		return a + b
	}
	return a + " " + b
}
