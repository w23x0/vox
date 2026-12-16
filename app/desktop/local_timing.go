package desktop

import (
	"bytes"
	"strings"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// 一次处理只观测第一条结果。起点是首次送入帧，多个订阅共享同一个时钟。
// begin、observe、estimate 都由宿主在 h.mu 内调用。
type localTiming struct {
	started  time.Time
	sample   *localTimingSample
	sentence string // 仅等待第一条可读译文定稿时保留 ID
}

func (c *localTiming) begin() {
	if c.started.IsZero() {
		c.started = time.Now()
	}
}

// 弱指针只比较实例身份，不延长来源流或含密钥的配置快照的生命期。
// 授权状态、显示名和候选上已有的耗时都不参与匹配。
type localTimingKey struct {
	origin          weak.Pointer[liveStream]
	config          weak.Pointer[built]
	at, model, via  string
	payment         routing.Payment
	input, output   routing.Info
	inputRate, rate int
	variant         string
}

func (t localTransform) timingKey() localTimingKey {
	m := t.model
	return localTimingKey{
		origin: weak.Make(t.origin), config: weak.Make(t.config),
		at: m.At, model: m.Name, via: m.Via, payment: m.Payment,
		input: m.Input, output: m.Output, inputRate: t.inputRate, rate: t.rate, variant: t.variant,
	}
}

const (
	localTimingAge   = 10 * time.Minute
	localTimingLimit = 128
)

type localTimingSample struct {
	at      time.Time
	elapsed routing.Timing
}

type localTimings struct {
	samples map[localTimingKey]*localTimingSample
}

func (s *localTimingSample) current() routing.Timing {
	if s != nil && time.Since(s.at) < localTimingAge {
		return s.elapsed
	}
	return routing.Timing{}
}

func (ts *localTimings) estimate(t localTransform) routing.Timing {
	// 保留显式分段（包括实测的零），不把两次调用的首条和定稿拼起来。
	if t.model.Elapsed != (routing.Timing{}) || t.origin == nil || t.origin.closed {
		return t.model.Elapsed
	}
	key := t.timingKey()
	if s := ts.samples[key]; s != nil {
		if time.Since(s.at) < localTimingAge {
			return s.elapsed
		}
		delete(ts.samples, key)
	}
	return routing.Timing{}
}

func (ts *localTimings) observe(t localTransform, clock *localTiming, f contract.Frame) {
	if clock.started.IsZero() || clock.sample != nil && clock.sentence == "" || t.origin == nil || t.origin.closed {
		return
	}
	now := time.Now()
	delay := now.Sub(clock.started)
	if delay < 0 {
		return
	}
	var elapsed routing.Timing
	kind := t.model.Output.Kind
	if kind == routing.Captions {
		var c contract.Caption
		if f.Kind != contract.KindText || f.Codec != contract.CodecCaption ||
			plugin.Decode(f.Data, &c) != nil || strings.TrimSpace(c.ID) == "" {
			return
		}
		if s := clock.sample; s != nil {
			// 只补本次处理自己的样本。迟到的定稿不能覆盖新调用或续期。
			if now.Sub(s.at) >= localTimingAge {
				clock.sentence = ""
			} else if c.Final && c.ID == clock.sentence && ts.samples[t.timingKey()] == s {
				s.elapsed.Observe(c, delay)
				if s.elapsed.Final.Known() {
					clock.sentence = ""
				}
			}
			return
		}
		elapsed.Observe(c, delay)
		if !elapsed.First.Known() {
			return
		}
		if !elapsed.Final.Known() {
			clock.sentence = c.ID
		}
	} else {
		// PCM、图片和文字帧都没有语句定稿标记，文字还可能只是增量。
		if clock.sample != nil || !matchesStream(plugin.KindName(kind), f) ||
			kind == routing.Text && (!utf8.Valid(f.Data) || len(bytes.TrimSpace(f.Data)) == 0) {
			return
		}
		elapsed.First = routing.Delay{Duration: delay, Basis: routing.Measured}
	}
	clock.sample = &localTimingSample{at: now, elapsed: elapsed}
	ts.store(t.timingKey(), clock.sample)
}

func (ts *localTimings) store(key localTimingKey, sample *localTimingSample) {
	if ts.samples == nil {
		ts.samples = make(map[localTimingKey]*localTimingSample)
	}
	var oldest localTimingKey
	var at time.Time
	for k, s := range ts.samples {
		if sample.at.Sub(s.at) >= localTimingAge {
			delete(ts.samples, k)
		} else if at.IsZero() || s.at.Before(at) {
			oldest, at = k, s.at
		}
	}
	if len(ts.samples) >= localTimingLimit && ts.samples[key] == nil {
		delete(ts.samples, oldest)
	}
	ts.samples[key] = sample
}

// 只有宿主采集的麦克风自动使用原声起点。外部输入未报告的时间保持未知，
// 本机已生成的结果沿实际处理链取样。
func (s *liveStream) elapsed() routing.Timing {
	if p := s.producer; p != nil {
		return p.input.elapsed().Add(p.timing.sample.current())
	}
	if s.Microphone {
		return routing.Original(s.source, s.info()).Elapsed
	}
	return s.prior.current()
}
