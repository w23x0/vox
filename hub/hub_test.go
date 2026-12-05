package hub

import (
	"context"
	"errors"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// 慢订阅者（这里干脆一帧都不读）只影响自己：
// 来源 Put 从不阻塞；快订阅者一帧不少；慢的 Realtime 丢旧帧，慢的 Reliable 被踢出。
func TestSlowSubscriberOnlyHurtsItself(t *testing.T) {
	h := New()
	fast := h.Subscribe(queue.Reliable, 1000)
	slowRT := h.Subscribe(queue.Realtime, 4)
	slowRel := h.Subscribe(queue.Reliable, 4)

	const n = 100
	for i := range uint64(n) {
		// 如果 hub 为慢订阅者阻塞，这里会卡死，测试超时失败。
		if err := h.Put(context.Background(), contract.Frame{Kind: contract.KindText, Seq: i}); err != nil {
			t.Fatal(err)
		}
	}
	h.Close()

	count := 0
	for f := range fast.C() {
		if f.Seq != uint64(count) {
			t.Fatalf("fast subscriber: got seq %d, want %d", f.Seq, count)
		}
		count++
	}
	if count != n || fast.Err() != nil {
		t.Fatalf("fast subscriber got %d frames err=%v, want %d nil", count, fast.Err(), n)
	}
	if slowRT.Dropped() != n-4 {
		t.Fatalf("slow realtime dropped=%d, want %d", slowRT.Dropped(), n-4)
	}
	if !errors.Is(slowRel.Err(), ErrSlowConsumer) {
		t.Fatalf("slow reliable err=%v, want ErrSlowConsumer", slowRel.Err())
	}
}
