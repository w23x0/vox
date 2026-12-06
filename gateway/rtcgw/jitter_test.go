package rtcgw

import (
	"testing"
	"time"

	"github.com/pion/rtp"
)

func pk(seq uint16) *rtp.Packet { return &rtp.Packet{Header: rtp.Header{SequenceNumber: seq}} }

func seqs(rs []released) (s []uint16, lost []int) {
	for _, r := range rs {
		s = append(s, r.pkt.SequenceNumber)
		lost = append(lost, r.lost)
	}
	return
}

func TestJitterReorderAndExpire(t *testing.T) {
	j := newJitter(100 * time.Millisecond)
	t0 := time.Unix(0, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	// 按序：立即交出，没有延迟。
	out := j.push(pk(65534), at(0), nil)
	out = j.push(pk(65535), at(20), out)
	// 65535 → 0 回绕，然后 1 丢了，2、3 先到。
	out = j.push(pk(0), at(40), out)
	out = j.push(pk(2), at(80), out)
	out = j.push(pk(3), at(100), out)
	if s, _ := seqs(out); len(s) != 3 || s[2] != 0 {
		t.Fatalf("缺口前应交出 65534 65535 0，得到 %v", s)
	}
	// 1 被重传补上：1 2 3 一起交出，没有丢失。
	out = j.push(pk(1), at(120), nil)
	if s, l := seqs(out); len(s) != 3 || s[0] != 1 || s[2] != 3 || l[0] != 0 {
		t.Fatalf("补上后应交出 1 2 3，得到 %v %v", s, l)
	}
	// 重复到达：丢弃并计为 late。
	if out = j.push(pk(2), at(130), nil); len(out) != 0 || j.late != 1 {
		t.Fatalf("重复包应被丢弃，out=%v late=%d", out, j.late)
	}
	// 4、5 丢了，6 到；等到 deadline 前不交，过了 deadline 交出 6 并报丢 2 个。
	out = j.push(pk(6), at(200), nil)
	if out = j.expire(at(299), out); len(out) != 0 {
		t.Fatalf("还没到 deadline 不该交出: %v", out)
	}
	if d, ok := j.deadline(); !ok || !d.Equal(at(300)) {
		t.Fatalf("deadline = %v %v", d, ok)
	}
	out = j.expire(at(300), nil)
	if s, l := seqs(out); len(s) != 1 || s[0] != 6 || l[0] != 2 {
		t.Fatalf("应交出 6（丢 2），得到 %v %v", s, l)
	}
	// 放弃之后才到的 4：late。
	if out = j.push(pk(4), at(310), nil); len(out) != 0 || j.late != 2 {
		t.Fatalf("迟到包应丢弃，out=%v late=%d", out, j.late)
	}
	if j.delivered != 7 || j.lost != 2 {
		t.Fatalf("delivered=%d lost=%d", j.delivered, j.lost)
	}
}

func TestJitterResyncOnBigJump(t *testing.T) {
	j := newJitter(time.Second)
	now := time.Now()
	j.push(pk(10), now, nil)
	j.push(pk(12), now, nil) // 11 缺
	out := j.push(pk(10+maxPending+5), now, nil)
	if s, l := seqs(out); len(s) != 2 || s[0] != 12 || l[0] != 1 || s[1] != 10+maxPending+5 {
		t.Fatalf("大跳跃应先交出攒着的 12 再重新同步，得到 %v %v", s, l)
	}
}
