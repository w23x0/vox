package desktop

import (
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
)

// 协作时要告诉对方本机翻译大约多久出字。每次调用只记第一条结果，从送进第一帧声音算起。
// 样本记在来源流上，只供同一路来源、同一个模型和语言的下一次协商使用。都由 h.mu 保护。
type localTiming struct {
	started  time.Time
	sample   *timing.Sample
	captions routing.CaptionTiming
}

type sampleKey struct {
	translationKey
	kind string
}

func (o *translated) sampleKey() sampleKey { return sampleKey{o.call.key, o.stream.Kind} }

func (c *localTiming) begin() {
	if c.started.IsZero() {
		c.started = time.Now()
	}
}

func (c *localTiming) complete() bool {
	return c.sample != nil && (!c.captions.Timing().First.Known() || c.captions.Timing().Final.Known() || time.Since(c.sample.At) >= timing.Age)
}

// observe 用一帧已核对过类型的结果计时。
func (s *liveStream) observe(o *translated, f contract.Frame) {
	clock := &o.clock
	if clock.started.IsZero() || clock.complete() || s.closed {
		return
	}
	now := time.Now()
	delay := now.Sub(clock.started)
	var elapsed routing.Timing
	if f.Codec == contract.CodecCaption {
		var c contract.Caption
		if plugin.Decode(f.Data, &c) != nil || !clock.captions.Observe(c, delay) {
			return
		}
		elapsed = clock.captions.Timing()
	} else {
		elapsed.First = routing.Delay{Duration: delay, Basis: routing.Measured} // 声音没有定稿标记
	}
	clock.sample = s.samples.Record(o.sampleKey(), clock.sample, now, elapsed)
}

// elapsed 是从原声到这一路内容的耗时。只有宿主采集的麦克风能确定起点，
// 外部来源没报告的时间保持未知，译文和译音沿来源累计。
func (s *liveStream) elapsed() routing.Timing {
	if o := s.producer; o != nil {
		return o.call.input.elapsed().Add(o.clock.sample.Current())
	}
	if s.Microphone {
		return routing.Original(s.source, s.info()).Elapsed
	}
	return s.prior.Current()
}

func (s *liveStream) info() routing.Info {
	return routing.Info{Kind: plugin.Kind(s.Kind), Language: s.Language}
}
