package rtcgw

import (
	"time"

	"github.com/pion/rtp"
)

// maxPending：最多为一个缺口攒多少个后续包。再多说明流重启或断了很久，直接重新同步。
const maxPending = 512

// jitter 把乱序到达（包括 NACK 重传回来）的 RTP 包排回顺序，并判定哪些包确实丢了。
//
// 没有缺口时包一到就交出，不加任何延迟；出现缺口时，后面的包先攒着，
// 等缺的包被重传补上，或者缺口后最早到的那个包已经等了 wait 还没补上，才放弃缺口、继续往下交。
// 所以 wait 只在丢包时才体现为延迟，它应该覆盖「一次 NACK 间隔 + 一个 RTT」。
type jitter struct {
	wait    time.Duration
	started bool
	next    uint16 // 期待交出的下一个序号
	pending map[uint16]arrival

	// 统计
	delivered uint64 // 交出的包
	filled    uint64 // 交出时曾经在缺口之后等过的包（乱序或重传补上）
	lost      uint64 // 判定丢失的包
	late      uint64 // 放弃之后才到、或重复到达的包
}

type arrival struct {
	pkt *rtp.Packet
	at  time.Time
}

// released 是按序交出的一个包；lost 是它前面被判定丢失的包数（用于丢包隐藏）。
type released struct {
	pkt  *rtp.Packet
	lost int
}

func newJitter(wait time.Duration) *jitter {
	return &jitter{wait: wait, pending: map[uint16]arrival{}}
}

// push 收进一个包，把因此可以交出的包按序追加到 out。
func (j *jitter) push(p *rtp.Packet, now time.Time, out []released) []released {
	if !j.started {
		j.started, j.next = true, p.SequenceNumber
	}
	d := int16(p.SequenceNumber - j.next)
	switch {
	case d < 0:
		j.late++
		return out
	case d == 0:
		out = j.release(out, p, 0)
		return j.drain(out)
	case int(d) >= maxPending:
		// 跳得太远：把攒着的按序交完，再从这个包重新开始。
		for len(j.pending) > 0 {
			out = j.skipToFirst(out)
		}
		out = j.release(out, p, int(p.SequenceNumber-j.next))
		return out
	}
	if _, dup := j.pending[p.SequenceNumber]; dup {
		j.late++
		return out
	}
	j.pending[p.SequenceNumber] = arrival{pkt: p, at: now}
	return out
}

// expire 放弃已经等够 wait 的缺口。
func (j *jitter) expire(now time.Time, out []released) []released {
	for {
		d, ok := j.deadline()
		if !ok || now.Before(d) {
			return out
		}
		out = j.skipToFirst(out)
	}
}

// deadline 返回下一次需要调用 expire 的时刻：缺口后最早到达的包 + wait。
func (j *jitter) deadline() (time.Time, bool) {
	var first time.Time
	for _, a := range j.pending {
		if first.IsZero() || a.at.Before(first) {
			first = a.at
		}
	}
	return first.Add(j.wait), !first.IsZero()
}

// skipToFirst 放弃当前缺口：交出缺口后的第一个包（带上丢失数），再顺带交出连续的后续包。
func (j *jitter) skipToFirst(out []released) []released {
	var best uint16
	found := false
	for s := range j.pending {
		if !found || s-j.next < best-j.next {
			best, found = s, true
		}
	}
	if !found {
		return out
	}
	a := j.pending[best]
	delete(j.pending, best)
	out = j.release(out, a.pkt, int(best-j.next))
	return j.drain(out)
}

func (j *jitter) drain(out []released) []released {
	for {
		a, ok := j.pending[j.next]
		if !ok {
			return out
		}
		delete(j.pending, j.next)
		j.filled++
		out = j.release(out, a.pkt, 0)
	}
}

func (j *jitter) release(out []released, p *rtp.Packet, lost int) []released {
	j.delivered++
	j.lost += uint64(lost)
	j.next = p.SequenceNumber + 1
	return append(out, released{pkt: p, lost: lost})
}
