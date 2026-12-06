package nodegw

import (
	"errors"
	"testing"
	"time"

	"github.com/w23x0/Vox/node"
)

// 计数器：同时连接数、同时替人连的收字方（每台、总数）、令牌桶；release 还回去，只还一次；闲着且令牌满的调用方被忘掉。
func TestLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLimiter(Limits{Calls: 2, Outbound: 3, OutboundTotal: 4, OutboundRate: 1, OutboundBurst: 3})
	l.now = func() time.Time { return now }
	busy := func(caller string, out int) {
		t.Helper()
		if _, err := l.begin(caller, out); !errors.Is(err, node.ErrBusy) {
			t.Fatalf("%s %d: want busy, got %v", caller, out, err)
		}
	}
	ok := func(caller string, out int) func() {
		t.Helper()
		rel, err := l.begin(caller, out)
		if err != nil {
			t.Fatalf("%s %d: %v", caller, out, err)
		}
		return rel
	}
	busy("a", 4) // 一次超过每台上限
	r1 := ok("a", 2)
	busy("a", 2) // 每台同时 3 个
	r2 := ok("a", 0)
	busy("a", 0) // 每台同时 2 条连接
	r2()
	r2() // 只还一次
	r3 := ok("a", 1)
	r3()
	busy("a", 1) // 3 个令牌都用完了（2 + 1）
	busy("b", 3) // 总数：a 还占着 2，2 + 3 > 4
	r1()
	r4 := ok("b", 3)
	r4()
}

func TestLimiterTotalAndRefill(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLimiter(Limits{OutboundTotal: 4, OutboundRate: 1, OutboundBurst: 3})
	l.now = func() time.Time { return now }
	ra, err := l.begin("a", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.begin("b", 3); !errors.Is(err, node.ErrBusy) {
		t.Fatalf("total: %v", err)
	}
	rb, err := l.begin("b", 2)
	if err != nil {
		t.Fatal(err)
	}
	ra()
	rb()
	// a 的桶剩 1 个；过 1 秒补 1 个，过很久也只到 3 个。
	if _, err := l.begin("a", 2); !errors.Is(err, node.ErrBusy) {
		t.Fatalf("refill too early: %v", err)
	}
	now = now.Add(time.Second)
	r, err := l.begin("a", 2)
	if err != nil {
		t.Fatal(err)
	}
	r()
	now = now.Add(time.Hour)
	if _, err := l.begin("a", 4); !errors.Is(err, node.ErrBusy) {
		t.Fatalf("burst cap: %v", err)
	}
	r, err = l.begin("a", 3)
	if err != nil {
		t.Fatal(err)
	}
	r()
	// 令牌没满的留着（断开重连刷不满桶）；满了且闲着的忘掉。
	if _, kept := l.peers["a"]; !kept {
		t.Fatal("caller with a partly used bucket was forgotten")
	}
	now = now.Add(time.Hour)
	r, _ = l.begin("a", 0)
	r()
	if _, kept := l.peers["a"]; kept || len(l.peers) != 1 {
		t.Fatalf("idle callers not forgotten: %v", l.peers)
	}
	// nil 不限。
	var none *Limiter
	if r, err := none.begin("x", 100); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
}
