package chatbox

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

// —— 测试用 OSC 解码（独立于编码器实现，按规范逐字节解析）——

type oscMsg struct {
	at   time.Time
	addr string
	tags string // 不含开头的 ','
	args []any
}

func readOSCString(b []byte) (string, []byte, error) {
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return "", nil, fmt.Errorf("string not NUL-terminated")
	}
	n := (i/4 + 1) * 4
	if n > len(b) {
		return "", nil, fmt.Errorf("string padding truncated")
	}
	for _, c := range b[i:n] {
		if c != 0 {
			return "", nil, fmt.Errorf("non-NUL padding")
		}
	}
	return string(b[:i]), b[n:], nil
}

func decodeOSC(b []byte) (oscMsg, error) {
	var m oscMsg
	if len(b)%4 != 0 {
		return m, fmt.Errorf("packet length %d not a multiple of 4", len(b))
	}
	addr, rest, err := readOSCString(b)
	if err != nil {
		return m, err
	}
	tags, rest, err := readOSCString(rest)
	if err != nil {
		return m, err
	}
	if !strings.HasPrefix(tags, ",") {
		return m, fmt.Errorf("type tag %q lacks ','", tags)
	}
	m.addr, m.tags = addr, tags[1:]
	for _, t := range m.tags {
		switch t {
		case 's':
			var s string
			if s, rest, err = readOSCString(rest); err != nil {
				return m, err
			}
			m.args = append(m.args, s)
		case 'T':
			m.args = append(m.args, true)
		case 'F':
			m.args = append(m.args, false)
		case 'i':
			if len(rest) < 4 {
				return m, fmt.Errorf("int truncated")
			}
			m.args = append(m.args, int32(binary.BigEndian.Uint32(rest)))
			rest = rest[4:]
		default:
			return m, fmt.Errorf("unexpected type tag %q", t)
		}
	}
	if len(rest) != 0 {
		return m, fmt.Errorf("%d trailing bytes", len(rest))
	}
	return m, nil
}

// receiver 是本机一个真实 UDP 端口，扮演 VRChat 收 OSC 包。
type receiver struct {
	conn *net.UDPConn
	msgs chan oscMsg
	errs chan error
}

func listen(t *testing.T) *receiver {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &receiver{conn: conn, msgs: make(chan oscMsg, 1024), errs: make(chan error, 16)}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m, err := decodeOSC(buf[:n])
			if err != nil {
				r.errs <- fmt.Errorf("bad packet %q: %w", buf[:n], err)
				continue
			}
			m.at = time.Now()
			r.msgs <- m
		}
	}()
	t.Cleanup(func() { conn.Close() })
	return r
}

func (r *receiver) addr() string { return r.conn.LocalAddr().String() }

// collect 收包直到安静 quiet 这么久。
func (r *receiver) collect(t *testing.T, quiet time.Duration) []oscMsg {
	t.Helper()
	var out []oscMsg
	for {
		select {
		case m := <-r.msgs:
			out = append(out, m)
		case err := <-r.errs:
			t.Fatal(err)
		case <-time.After(quiet):
			return out
		}
	}
}

func inputs(msgs []oscMsg) []oscMsg {
	var out []oscMsg
	for _, m := range msgs {
		if m.addr == "/chatbox/input" {
			out = append(out, m)
		}
	}
	return out
}

// checkWire 核对每个包的地址和参数类型都符合官方文档。
func checkWire(t *testing.T, msgs []oscMsg) {
	t.Helper()
	for _, m := range msgs {
		switch m.addr {
		case "/chatbox/input":
			if m.tags != "sTF" {
				t.Errorf("/chatbox/input tags = %q, want sTF (text, send immediately, no sound)", m.tags)
				continue
			}
			s := m.args[0].(string)
			if n := units(s); n == 0 || n > MaxChars {
				t.Errorf("/chatbox/input text has %d UTF-16 units: %q", n, s)
			}
			if strings.ContainsAny(s, "\n\r\t") || s != strings.TrimSpace(s) {
				t.Errorf("/chatbox/input text not cleaned: %q", s)
			}
		case "/chatbox/typing":
			if m.tags != "T" && m.tags != "F" {
				t.Errorf("/chatbox/typing tags = %q, want T or F", m.tags)
			}
		default:
			t.Errorf("unexpected OSC address %q", m.addr)
		}
	}
}

// checkInterval 核对相邻两条 /chatbox/input 的到达间隔不小于 min（留 15ms 调度误差）。
func checkInterval(t *testing.T, in []oscMsg, min time.Duration) {
	t.Helper()
	for i := 1; i < len(in); i++ {
		if d := in[i].at.Sub(in[i-1].at); d < min-15*time.Millisecond {
			t.Errorf("input %d arrived %v after previous, want ≥ %v", i, d, min)
		}
	}
}

func tgt(id, text string, final bool) contract.Caption {
	return contract.Caption{Role: contract.CaptionTarget, ID: id, Text: text, Final: final}
}
func src(id, text string, final bool) contract.Caption {
	return contract.Caption{Role: contract.CaptionSource, ID: id, Text: text, Final: final}
}

// —— 编码 ——

func TestEncodeGolden(t *testing.T) {
	b, err := encodeMessage("/chatbox/input", "hi", true, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("/chatbox/input\x00\x00" + ",sTF\x00\x00\x00\x00" + "hi\x00\x00")
	if !bytes.Equal(b, want) {
		t.Fatalf("got %q\nwant %q", b, want)
	}
	b, _ = encodeMessage("/chatbox/typing", true)
	if want := []byte("/chatbox/typing\x00,T\x00\x00"); !bytes.Equal(b, want) {
		t.Fatalf("got %q\nwant %q", b, want)
	}
	if _, err := encodeMessage("chatbox", "x"); err == nil {
		t.Fatal("address without '/' accepted")
	}
	if _, err := encodeMessage("/a", 1.5); err == nil {
		t.Fatal("unsupported type accepted")
	}
}

// —— 切分 ——

func TestSplit(t *testing.T) {
	long := strings.Repeat("The storm is coming, so we should hurry to the lighthouse. ", 6)
	cases := []struct {
		name string
		in   string
	}{
		{"english sentences", clean(long)},
		{"chinese", strings.Repeat("我们应该八点出发，因为迈克之前赶不过来。", 12)},
		{"no break points", strings.Repeat("あ", 400)},
		{"emoji surrogate pairs", strings.Repeat("😀", 100)},
		{"mixed", strings.Repeat("Left, left! 左边，左边！🙂 ", 20)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parts := split(c.in, MaxChars)
			if len(parts) < 2 {
				t.Fatalf("expected several parts, got %d", len(parts))
			}
			for i, p := range parts {
				if units(p) > MaxChars || p == "" || !utf8Valid(p) {
					t.Errorf("part %d bad (%d units): %q", i, units(p), p)
				}
			}
			// 不丢字：去掉空格后拼回来等于原文去掉空格。
			if strip(strings.Join(parts, "")) != strip(c.in) {
				t.Errorf("parts do not reassemble to input")
			}
		})
	}
	// 有句末标点时在句末断，不在句中硬切。
	for _, p := range split(clean(long), MaxChars) {
		if !strings.HasSuffix(p, ".") {
			t.Errorf("english part does not end at a sentence boundary: %q", p)
		}
	}
	for _, p := range split(strings.Repeat("我们应该八点出发，因为迈克之前赶不过来。", 12), MaxChars) {
		if !strings.HasSuffix(p, "。") {
			t.Errorf("chinese part does not end at a sentence boundary: %q", p)
		}
	}
	if got := split("short", MaxChars); len(got) != 1 || got[0] != "short" {
		t.Errorf("short text split: %q", got)
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "�") == s }
func strip(s string) string   { return strings.ReplaceAll(s, " ", "") }

// —— 真实 UDP：节奏、合并、过滤、typing ——

func TestChatboxOverUDP(t *testing.T) {
	r := listen(t)
	timing := Timing{MinInterval: 400 * time.Millisecond, TypingIdle: 250 * time.Millisecond, MaxBacklog: 50}
	box, err := Dial(r.addr(), timing, "speak")
	if err != nil {
		t.Fatal(err)
	}

	// listen 流水线不在所选路里：既不发文本也不点亮 typing。
	box.Feed("listen", src("l1", "Hey, can you hear me", false))
	box.Feed("listen", tgt("l1t", "嘿，你能听见吗？", true))
	if got := r.collect(t, 150*time.Millisecond); len(got) != 0 {
		t.Fatalf("listen stream leaked: %+v", got)
	}

	// 说话中：typing 亮起。
	box.Feed("speak", src("s1", "我能听", false))
	m := r.collect(t, 100*time.Millisecond)
	if len(m) != 1 || m[0].addr != "/chatbox/typing" || m[0].args[0] != true {
		t.Fatalf("want typing on, got %+v", m)
	}

	// 三句定稿几乎同时到：第一句立刻发，后两句合成一条，隔 MinInterval 再发。
	box.Feed("speak", src("s1", "我能听见你。", true)) // 定稿原文：不发
	box.Feed("speak", tgt("t1", "I can hear you.", true))
	box.Feed("speak", tgt("t2", "  Welcome,\nwelcome. ", true)) // 换行、首尾空白要清掉
	box.Feed("speak", tgt("t3", "", true))                      // 空译文跳过
	box.Feed("speak", tgt("t4", "Then I'll lead the way.", true))
	// 一句超长的：按 144 切。
	long := strings.Repeat("I know a shortcut to the lighthouse, follow me and stay close. ", 5)
	box.Feed("speak", tgt("t5", long, true))

	msgs := r.collect(t, timing.MinInterval+timing.TypingIdle+300*time.Millisecond)
	checkWire(t, msgs)
	in := inputs(msgs)
	var texts []string
	for _, m := range in {
		texts = append(texts, m.args[0].(string))
	}
	parts := split(clean(long), MaxChars)
	want := append([]string{"I can hear you.", "Welcome, welcome. Then I'll lead the way."}, parts...)
	// 第 2 条之后：切出来的各段能合的也会合（每段已接近 144，实际不会合）。
	if fmt.Sprint(texts) != fmt.Sprint(want) {
		t.Fatalf("inputs:\n got %q\nwant %q", texts, want)
	}
	checkInterval(t, in, timing.MinInterval)
	if last := msgs[len(msgs)-1]; last.addr != "/chatbox/typing" || last.args[0] != false {
		t.Errorf("typing should end off, last packet %+v", last)
	}
	t.Logf("%d inputs, first→last %v", len(in), in[len(in)-1].at.Sub(in[0].at))

	// 改成只发 listen 流水线后，speak 流水线不再发。
	box.SetStreams("listen")
	box.Feed("speak", tgt("t6", "should not appear", true))
	box.Feed("listen", tgt("l2", "现在发程序声音。", true))
	msgs = r.collect(t, 200*time.Millisecond)
	if in := inputs(msgs); len(in) != 1 || in[0].args[0] != "现在发程序声音。" {
		t.Fatalf("after SetStreams: %+v", msgs)
	}

	// Close 时 typing 亮着要关掉；之后 Feed 无效。
	box.Feed("listen", src("l3", "还在说", false))
	r.collect(t, 50*time.Millisecond)
	box.Close()
	msgs = r.collect(t, 100*time.Millisecond)
	if len(msgs) != 1 || msgs[0].addr != "/chatbox/typing" || msgs[0].args[0] != false {
		t.Fatalf("close should turn typing off, got %+v", msgs)
	}
	box.Feed("listen", tgt("l4", "after close", true))
	box.Close() // 幂等
	if got := r.collect(t, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("sent after close: %+v", got)
	}
}

func TestBacklogCap(t *testing.T) {
	r := listen(t)
	box, err := Dial(r.addr(), Timing{MinInterval: 300 * time.Millisecond, TypingIdle: time.Second, MaxBacklog: 3}, "speak")
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	block := strings.Repeat("x", MaxChars) // 每段占满一条，不会合并
	for i := range 6 {
		box.Feed("speak", tgt(fmt.Sprint(i), fmt.Sprintf("%d%s", i, block[1:]), true))
	}
	in := inputs(r.collect(t, 500*time.Millisecond))
	// 第 0 段在第一次 Feed 时就可能已发出；无论如何最后 3 段一定在，且最旧的被丢掉。
	var heads []byte
	for _, m := range in {
		heads = append(heads, m.args[0].(string)[0])
	}
	if !strings.HasSuffix(string(heads), "345") || len(heads) > 4 {
		t.Fatalf("sent %q, want ...345 with older ones dropped", heads)
	}
}

// —— 真实录制回放：game-night.jsonl（两路同时说话），按录制时间轴加速回放 ——

type replayCase struct {
	name    string
	streams []string
	speedup float64
}

func TestReplayRecording(t *testing.T) {
	if testing.Short() {
		t.Skip("replays a recording in real time (sped up)")
	}
	snaps := loadRecording(t, "../../../app/recordings/samples/game-night.jsonl")
	cases := []replayCase{
		{"speak only (default)", []string{"speak"}, 8},
		// 两路都发 + 加速 16 倍：句子来得比间隔快得多，必须靠合并和排队。
		{"speak+listen fast", []string{"speak", "listen"}, 16},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { replay(t, snaps, c) })
	}
}

// snapshot 是录制文件里的一条字幕快照（captionfeed v1 格式，只取用得到的字段）。
type snapshot struct {
	T      int64  `json:"t"`
	Stream string `json:"stream"`
	ID     string `json:"id"`
	Role   string `json:"role"`
	Ref    string `json:"ref"`
	Text   string `json:"text"`
	Final  bool   `json:"final"`
}

func loadRecording(t *testing.T, path string) []snapshot {
	f, err := os.Open(path)
	if err != nil {
		t.Skipf("recording not available: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	sc.Scan() // Header
	var out []snapshot
	for sc.Scan() {
		var s snapshot
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func replay(t *testing.T, snaps []snapshot, c replayCase) {
	r := listen(t)
	// 节奏按加速比缩小，和真实时间轴下的 DefaultTiming 等价。
	scale := func(d time.Duration) time.Duration { return time.Duration(float64(d) / c.speedup) }
	timing := Timing{MinInterval: scale(DefaultTiming.MinInterval), TypingIdle: scale(DefaultTiming.TypingIdle), MaxBacklog: 1000}
	box, err := Dial(r.addr(), timing, c.streams...)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()

	want := map[string]bool{}
	for _, s := range c.streams {
		want[s] = true
	}
	// 期望发出的内容：所选各路的非空定稿译文，按到达顺序清理、切分。
	var segs []string
	start := time.Now()
	for _, s := range snaps {
		time.Sleep(time.Until(start.Add(scale(time.Duration(s.T) * time.Millisecond))))
		box.Feed(s.Stream, contract.Caption{Role: s.Role, ID: s.ID, Ref: s.Ref, Text: s.Text, Final: s.Final})
		if want[s.Stream] && s.Final && s.Role == contract.CaptionTarget && clean(s.Text) != "" {
			segs = append(segs, split(clean(s.Text), MaxChars)...)
		}
	}
	msgs := r.collect(t, timing.MinInterval*3+timing.TypingIdle)
	checkWire(t, msgs)
	in := inputs(msgs)
	checkInterval(t, in, timing.MinInterval)

	// 不丢不重、顺序不乱：把收到的各条按同样规则接起来，等于把各段依次接起来。
	var got, exp string
	for _, m := range in {
		got = join(got, m.args[0].(string))
	}
	for _, s := range segs {
		exp = join(exp, s)
	}
	if got != exp {
		t.Fatalf("content mismatch\n got %q\nwant %q", got, exp)
	}
	typingOn := 0
	for _, m := range msgs {
		if m.addr == "/chatbox/typing" && m.args[0] == true {
			typingOn++
		}
	}
	if typingOn == 0 {
		t.Error("typing indicator never turned on")
	}
	if last := msgs[len(msgs)-1]; last.addr != "/chatbox/typing" || last.args[0] != false {
		t.Errorf("typing should end off, last packet %+v", last)
	}
	merged := len(segs) - len(in)
	t.Logf("%s: %d sentences/segments → %d chatbox messages (%d merged), %d typing-on, min gap %v in recording time (replayed ×%.0f)",
		c.name, len(segs), len(in), merged, typingOn, minGap(in)*time.Duration(c.speedup), c.speedup)
	for _, m := range in {
		t.Logf("  +%6.2fs [%3d] %s", m.at.Sub(start).Seconds()*c.speedup, units(m.args[0].(string)), m.args[0])
	}
}

func minGap(in []oscMsg) time.Duration {
	var g time.Duration
	for i := 1; i < len(in); i++ {
		if d := in[i].at.Sub(in[i-1].at); g == 0 || d < g {
			g = d
		}
	}
	return g
}
