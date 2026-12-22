package transcribe

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/w23x0/Vox/contract"
)

// Collector 把识别会话输出的帧拼成文字。WAV 和 Stream 用它；直接和模型收发帧的程序（比如插件进程）
// 也可以用，不必自己处理改口、定稿和报错。不能并发使用。
type Collector struct {
	mode  contract.Mode
	plain strings.Builder // 纯文本帧
	whole strings.Builder // 整段识别里的定稿字幕，不要求带句子编号
	order []string        // 字幕句子第一次出现的先后
	texts map[string]string
	final map[string]bool
	last  Partial
	err   error
}

// NewCollector 按会话的形态收集：Duplex 只认字幕快照，其余形态优先用纯文本。
func NewCollector(mode contract.Mode) *Collector {
	return &Collector{mode: mode, texts: map[string]string{}, final: map[string]bool{}}
}

// Add 收下一帧。Duplex 识别的文字有变化时返回新的预览和 true。
func (c *Collector) Add(f contract.Frame) (Partial, bool) {
	switch {
	case f.Kind == contract.KindText && f.Codec == contract.CodecText:
		if c.mode != contract.Duplex {
			c.plain.Write(f.Data)
		} else if c.err == nil {
			// Duplex 识别按约定只发字幕；发了纯文本说明 driver 不守约定，报出来，不悄悄拼进去。
			c.err = errors.New("transcribe: model sent plain text in a duplex recognition session")
		}
	case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
		var s contract.Caption
		if json.Unmarshal(f.Data, &s) != nil || s.Role != contract.CaptionSource || c.final[s.ID] {
			return c.last, false // 定稿之后同一句的快照不该再来，来了也不改
		}
		if c.mode != contract.Duplex {
			if s.Final {
				c.whole.WriteString(s.Text)
			}
			return c.last, false
		}
		if _, seen := c.texts[s.ID]; !seen {
			c.order = append(c.order, s.ID)
		}
		c.texts[s.ID], c.final[s.ID] = s.Text, s.Final
		if p := c.partial(); p != c.last {
			c.last = p
			return p, true
		}
	case f.IsControl(contract.CtlTurnEnd):
		if err := turnFailure(f); err != nil && !errors.Is(c.err, ErrTurn) {
			c.err = err
		}
	}
	return c.last, false
}

// Text 返回全文，会话输出结束后调用。模型报告失败，或实时识别还有没定稿的句子时报错。
func (c *Collector) Text() (string, error) {
	if c.err != nil {
		return "", c.err
	}
	// 纯文本和字幕都发的（开了 diarize 的百炼：每句一条字幕 + 一个全文）只取纯文本，免得同一段话拼两遍。
	if c.mode != contract.Duplex {
		if c.plain.Len() > 0 {
			return c.plain.String(), nil
		}
		return c.whole.String(), nil
	}
	var b strings.Builder
	for _, id := range c.order {
		if !c.final[id] {
			return "", ErrUnfinished
		}
		b.WriteString(c.texts[id])
	}
	return b.String(), nil
}

func (c *Collector) partial() Partial {
	var all, fin strings.Builder
	prefix := true // 定稿部分只算开头连续定稿的句子：中间还有没定稿的句子时，后面的也可能还要接上它
	for _, id := range c.order {
		all.WriteString(c.texts[id])
		if prefix && c.final[id] {
			fin.WriteString(c.texts[id])
		} else {
			prefix = false
		}
	}
	return Partial{Text: all.String(), Final: fin.String()}
}
