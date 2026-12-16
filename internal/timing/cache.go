// Package timing 保存各处理步骤最近一次调用的计时。由调用方在自己的锁内读写。
package timing

import (
	"time"

	"github.com/w23x0/Vox/routing"
)

const (
	Age   = 10 * time.Minute
	Limit = 128
)

// Sample 只含首条出现的时刻和处理耗时。等待下游接收、补定稿都不延长寿命。
type Sample struct {
	At      time.Time
	Elapsed routing.Timing
}

func (s *Sample) Current() routing.Timing {
	if s != nil && time.Since(s.At) < Age {
		return s.Elapsed
	}
	return routing.Timing{}
}

type Cache[K comparable] map[K]*Sample

// Record 在交付成功后记录。第一次传入 nil，此后传回同一指针，防止新旧调用串句。
func (c *Cache[K]) Record(key K, prev *Sample, at time.Time, elapsed routing.Timing) *Sample {
	if prev != nil {
		if (*c)[key] == prev && time.Since(prev.At) < Age && elapsed.First == prev.Elapsed.First && elapsed.Final.Known() && !prev.Elapsed.Final.Known() && elapsed.Valid() {
			prev.Elapsed = elapsed
		}
		return prev
	}
	s := &Sample{At: at, Elapsed: elapsed}
	if !elapsed.First.Known() || !elapsed.Valid() || time.Since(at) >= Age {
		return s
	}
	if *c == nil {
		*c = make(Cache[K])
	}
	m := *c
	if current := m[key]; current != nil && current.At.After(at) {
		return s
	}
	now := time.Now()
	var oldest K
	var first time.Time
	for k, v := range m {
		if now.Sub(v.At) >= Age {
			delete(m, k)
		} else if first.IsZero() || v.At.Before(first) {
			oldest, first = k, v.At
		}
	}
	if len(m) >= Limit && m[key] == nil {
		if at.Before(first) {
			return s
		}
		delete(m, oldest)
	}
	m[key] = s
	return s
}
