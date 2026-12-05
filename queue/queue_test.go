package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

func frame(seq uint64) contract.Frame { return contract.Frame{Kind: contract.KindAudio, Seq: seq} }

// Reliable：满了阻塞（不丢），消费一帧后生产者继续；阻塞中的 Put 可被 ctx 取消。
func TestReliableBlocksAndNeverDrops(t *testing.T) {
	q := New(Reliable, 2)
	ctx := context.Background()
	for i := range uint64(2) {
		if err := q.Put(ctx, frame(i)); err != nil {
			t.Fatal(err)
		}
	}

	put := make(chan error, 1)
	go func() { put <- q.Put(ctx, frame(2)) }()
	select {
	case err := <-put:
		t.Fatalf("Put on full Reliable queue returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	<-q.C() // 腾出一个位置
	if err := <-put; err != nil {
		t.Fatal(err)
	}
	q.Close()
	var got []uint64
	for f := range q.C() {
		got = append(got, f.Seq)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 || q.Dropped() != 0 {
		t.Fatalf("got %v dropped=%d, want [1 2] dropped=0", got, q.Dropped())
	}

	q2 := New(Reliable, 1)
	_ = q2.Put(ctx, frame(0))
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := q2.Put(cctx, frame(1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded, got %v", err)
	}
}

// Realtime：永不阻塞，满了丢最旧的并计数，留下的是最新的那几帧。
func TestRealtimeDropsOldest(t *testing.T) {
	q := New(Realtime, 3)
	for i := range uint64(10) {
		if err := q.Put(context.Background(), frame(i)); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	var got []uint64
	for f := range q.C() {
		got = append(got, f.Seq)
	}
	if len(got) != 3 || got[0] != 7 || got[2] != 9 {
		t.Fatalf("got %v, want [7 8 9]", got)
	}
	if q.Dropped() != 7 {
		t.Fatalf("dropped=%d, want 7", q.Dropped())
	}
}
