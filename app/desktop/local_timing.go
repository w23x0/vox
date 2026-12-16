package desktop

import (
	"bytes"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

// 一次处理只观测第一条结果。起点是首次送入帧，多个订阅共享同一个时钟。
// begin、observe、estimate 都由宿主在 h.mu 内调用。
type localTiming struct {
	started  time.Time
	sample   *timing.Sample
	captions routing.CaptionTiming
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
	generation      uint64
	at, model, via  string
	payment         routing.Payment
	input, output   routing.Info
	inputRate, rate int
	variant         string
}

func (t localTransform) timingKey() localTimingKey {
	m := t.model
	return localTimingKey{
		origin: weak.Make(t.origin), config: weak.Make(t.config), generation: t.generation,
		at: m.At, model: m.Name, via: m.Via, payment: m.Payment,
		input: m.Input, output: m.Output, inputRate: t.inputRate, rate: t.rate, variant: t.variant,
	}
}

type localTimings struct {
	samples timing.Cache[localTimingKey]
}

func (ts *localTimings) estimate(t localTransform) routing.Timing {
	// 保留显式分段（包括实测的零），不把两次调用的首条和定稿拼起来。
	if t.model.Elapsed != (routing.Timing{}) || t.origin == nil || t.origin.closed {
		return t.model.Elapsed
	}
	return ts.samples[t.timingKey()].Current()
}

func (c *localTiming) complete() bool {
	return c.sample != nil && (!c.captions.Timing().First.Known() || c.captions.Timing().Final.Known() || time.Since(c.sample.At) >= timing.Age)
}

func (ts *localTimings) observe(t localTransform, clock *localTiming, f contract.Frame) bool {
	if clock.started.IsZero() || clock.complete() || t.origin == nil || t.origin.closed {
		return false
	}
	now := time.Now()
	delay := now.Sub(clock.started)
	if delay < 0 {
		return false
	}
	var elapsed routing.Timing
	kind := t.model.Output.Kind
	if kind == routing.Captions {
		var c contract.Caption
		if f.Kind != contract.KindText || f.Codec != contract.CodecCaption ||
			plugin.Decode(f.Data, &c) != nil || !clock.captions.Observe(c, delay) {
			return false
		}
		elapsed = clock.captions.Timing()
	} else {
		// PCM、图片和文字帧都没有语句定稿标记，文字还可能只是增量。
		if !matchesStream(plugin.KindName(kind), f) ||
			kind == routing.Text && (!utf8.Valid(f.Data) || len(bytes.TrimSpace(f.Data)) == 0) {
			return false
		}
		elapsed.First = routing.Delay{Duration: delay, Basis: routing.Measured}
	}
	clock.sample = ts.samples.Record(t.timingKey(), clock.sample, now, elapsed)
	return clock.sample.Elapsed == elapsed
}

// 只有宿主采集的麦克风自动使用原声起点。外部输入未报告的时间保持未知，
// 本机已生成的结果沿实际处理链取样。
func (s *liveStream) elapsed() routing.Timing {
	if p := s.producer; p != nil {
		return p.input.elapsed().Add(p.timing.sample.Current())
	}
	if s.Microphone {
		return routing.Original(s.source, s.info()).Elapsed
	}
	return s.prior.Current()
}
