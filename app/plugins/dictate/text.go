package main

import (
	"strings"
	"unicode"
)

// cleanText 在插件本地整理识别结果（和旧核心的 CleanText 规则一致）。
// strip 关着时原样返回；开着时标点换成空白、连续空白折成一个、去掉首尾空白；
// sentenceBreak 再开着时句末标点换成换行。小数、千分位和词中撇号保留。
func cleanText(text string, strip, sentenceBreak bool) string {
	if !strip {
		return text
	}
	rs := []rune(text)
	var b strings.Builder
	for i, r := range rs {
		if !unicode.IsPunct(r) {
			b.WriteRune(r)
			continue
		}
		var prev, next rune
		if i > 0 {
			prev = rs[i-1]
		}
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		switch {
		case keepPunct(r, prev, next):
			b.WriteRune(r)
		case sentenceBreak && strings.ContainsRune("。！？；…؟.!?;", r):
			b.WriteByte('\n')
		default:
			b.WriteByte(' ')
		}
	}
	return collapseSpace(b.String())
}

func keepPunct(r, prev, next rune) bool {
	if prev == 0 || next == 0 {
		return false
	}
	isDigit := func(c rune) bool { return c >= '0' && c <= '9' }
	if (r == '.' || r == ',') && isDigit(prev) && isDigit(next) {
		return true
	}
	alnum := func(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) }
	return (r == '\'' || r == '’') && alnum(prev) && alnum(next)
}

func collapseSpace(s string) string {
	var b strings.Builder
	space, newline := false, false
	for _, r := range s {
		switch {
		case r == '\n':
			newline, space = true, false
		case unicode.IsSpace(r):
			space = true
		default:
			if newline && b.Len() > 0 {
				b.WriteByte('\n')
			} else if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			newline, space = false, false
			b.WriteRune(r)
		}
	}
	return b.String()
}
