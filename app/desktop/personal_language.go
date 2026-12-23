package desktop

import (
	"errors"
	"strings"

	"github.com/w23x0/Vox/app/plugin"
)

var errNoPersonalLanguage = errors.New("请先设置个人目标语种")

// 偏好属于宿主，不改写插件设置或已授权的处理。待选需求的原版本必须失效，
// 否则按旧语种预检的授权可能在确认时启动另一种处理。
func (h *pluginHost) setPersonalLanguage(language string) error {
	language = strings.ToLower(strings.TrimSpace(language))
	if !plugin.Language(language) {
		return errors.New("个人目标语种无效")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("Vox 正在退出")
	}
	old := h.personalLanguage
	if old == language {
		return nil
	}
	h.personalLanguage = language
	if err := h.save(); err != nil {
		h.personalLanguage = old
		return err
	}
	for _, p := range h.plugins {
		if p.run == nil {
			continue
		}
		if p.run.out != nil {
			h.queue(p.run, delivery{msg: plugin.Message{Op: "language", Language: language}})
		}
		for _, sub := range p.run.requests {
			if sub.personal && sub.result == nil {
				sub.language, sub.revision = language, h.number()
			}
		}
	}
	h.signal()
	return nil
}
