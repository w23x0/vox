package timing

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/routing"
)

func TestOverlappingCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache Cache[string]
		first := routing.Timing{First: routing.Delay{Duration: 10 * time.Millisecond, Basis: routing.Measured}}
		old := cache.Record("m", nil, time.Now(), first)
		time.Sleep(time.Second)
		blocked := time.Now()
		time.Sleep(time.Second)
		current := cache.Record("m", nil, time.Now(), first)
		// 旧请求的交付晚于新请求，即便耗时相同也只能补当前请求自己的定稿。
		final := first
		final.Final = routing.Delay{Duration: time.Second, Basis: routing.Measured}
		late := cache.Record("m", nil, blocked, final)
		cache.Record("m", old, time.Now(), final)
		cache.Record("m", late, time.Now(), final)
		if cache["m"] != current || cache["m"].Current() != first {
			t.Fatal("旧预览或定稿覆盖新调用")
		}
		time.Sleep(Age - time.Second)
		cache.Record("m", current, time.Now(), final)
		if cache["m"].Current() != final {
			t.Fatal("没有补上同次调用的定稿")
		}
		time.Sleep(time.Second)
		cache.Record("m", nil, blocked, first)
		if cache["m"].Current() != (routing.Timing{}) {
			t.Fatal("延迟交付或定稿延长了样本寿命")
		}
	})
}
