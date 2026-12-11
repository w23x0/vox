// Package chatbox 把字幕送进 VRChat 的聊天框（chatbox），走 VRChat 官方公开的 OSC 协议（UDP）。
//
// 官方文档（以它为准）：
//   - https://docs.vrchat.com/docs/osc-overview ：VRChat 默认在 9000 端口收 OSC。
//   - https://docs.vrchat.com/docs/osc-as-input-controller ：
//     /chatbox/input s b n —— s 文本；b=true 跳过键盘直接发出；n=false 不播通知音（不带时默认 true）。
//     /chatbox/typing b —— 开关「正在输入」指示。
//     聊天框文本上限 144 字符，最多显示 9 行（换行和自动折行都算）。
//
// 官方文档没有写聊天框的发送频率上限，但 VRChat 确实有刷屏保护：发得太快会被禁言几十秒，
// 期间的消息全丢（官方反馈板上用户报告约「5 秒内 5 条」，见
// https://feedback.vrchat.com/bug-reports/p/chatbox-rate-limiting-too-aggressive ）。
// 所以这里按保守的固定间隔发：两条消息之间至少隔 DefaultTiming.MinInterval；
// 间隔内到的句子先排队，到点时把能拼进 144 字的几句合成一条发出。
//
// 发什么由调用方按路（stream）选：App 默认只发 speak 流水线（麦克风）的定稿译文——把我说的话的译文显示在我头顶，让别人看懂；
// listen 流水线（程序声音）是别人说的话，发到我头顶一般没有意义，默认不发。
package chatbox

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
)

// 默认地址：VRChat 跑在本机、用默认 OSC 端口。
const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 9000
)

// Config 是 VRChat 聊天框输出的用户设置（插件设置，由外壳按插件清单存）。
type Config struct {
	Host   string `json:"host"`
	Port   int    `json:"port"`
	Speak  bool   `json:"speak"`  // 发 speak 流水线（麦克风）的定稿译文（默认开）
	Listen bool   `json:"listen"` // 发 listen 流水线（程序声音）的定稿译文（默认关）
}

// DefaultConfig 是第一次使用时的设置：发往本机 9000，只发 speak 流水线。
func DefaultConfig() Config {
	return Config{Host: DefaultHost, Port: DefaultPort, Speak: true}
}

// Normalize 补齐空地址和空端口。
func (c Config) Normalize() Config {
	c.Host = strings.TrimSpace(c.Host)
	if c.Host == "" {
		c.Host = DefaultHost
	}
	if c.Port == 0 {
		c.Port = DefaultPort
	}
	return c
}

// Validate 检查端口范围。地址能否解析在 Dial 时才知道。
func (c Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("端口 %d 不在 1–65535 之间", c.Port)
	}
	return nil
}

// Addr 返回 host:port。
func (c Config) Addr() string { return net.JoinHostPort(c.Host, fmt.Sprint(c.Port)) }

// Streams 返回要发的路。
func (c Config) Streams() []string {
	var s []string
	if c.Speak {
		s = append(s, "speak")
	}
	if c.Listen {
		s = append(s, "listen")
	}
	return s
}

// Timing 是发送节奏。
type Timing struct {
	// MinInterval：两条 /chatbox/input 之间至少隔这么久，避开 VRChat 的刷屏保护。
	MinInterval time.Duration
	// TypingIdle：最后一次收到「还在说」（未定稿的快照）之后这么久没有新的，就关掉 typing 指示。
	// 连续说话时句子之间也一直有未定稿快照，指示不会一句一闪。
	TypingIdle time.Duration
	// MaxBacklog：排队的段数上限，超了丢最旧的。正常说话远到不了（每 MinInterval 能发 144 字），
	// 只防异常情况下越积越多、头顶显示的永远是几分钟前的话。
	MaxBacklog int
}

// DefaultTiming 是 App 用的节奏。2 秒一条比用户报告的限额（约 1 秒一条）留了一倍余量。
var DefaultTiming = Timing{MinInterval: 2 * time.Second, TypingIdle: 2 * time.Second, MaxBacklog: 10}

// Chatbox 是一个到 VRChat 的聊天框输出。Feed 不阻塞，可在流水线回调里直接调用；真正的发送在自己的 goroutine 里按节奏进行。
type Chatbox struct {
	conn   *net.UDPConn
	to     *net.UDPAddr
	timing Timing

	mu          sync.Mutex
	streams     map[string]bool
	queue       []string  // 待发的段，每段 ≤ MaxChars
	lastPartial time.Time // 最后一次收到未定稿快照的时刻，零值 = 没有
	closed      bool

	wake chan struct{}
	stop chan struct{}
	done chan struct{}

	// 以下只在 run 所在的 goroutine 里读写。
	lastSend time.Time
	typing   bool
	failing  bool // 上一次写 socket 失败（只在 正常 ⇄ 失败 切换时打日志）
}

// Dial 建一个发往 addr（host:port）的聊天框输出，只发 streams 里这几路。UDP 无连接：对端没开 VRChat 也能建成功，发出的包只是没人收。
func Dial(addr string, timing Timing, streams ...string) (*Chatbox, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("VRChat 地址无效：%w", err)
	}
	// 不用连接式 UDP（DialUDP）：那样对端端口没人听时内核会把 ICMP「端口不可达」记在 socket 上，
	// 下一次写直接报错、包也不发——VRChat 刚启动的那一刻就会丢一句。非连接 socket 收不到这类错误。
	network := "udp6"
	if ua.IP.To4() != nil {
		network = "udp4"
	}
	conn, err := net.ListenUDP(network, nil)
	if err != nil {
		return nil, fmt.Errorf("VRChat 输出打不开：%w", err)
	}
	c := &Chatbox{conn: conn, to: ua, timing: timing, wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	c.SetStreams(streams...)
	go c.run()
	return c, nil
}

// SetStreams 换成只发这几路（不影响已经排队的句子）。
func (c *Chatbox) SetStreams(streams ...string) {
	m := make(map[string]bool, len(streams))
	for _, s := range streams {
		m[s] = true
	}
	c.mu.Lock()
	c.streams = m
	c.mu.Unlock()
}

// Feed 收一条字幕快照（captionfeed / contract.Caption 的语义：同一句的后一条覆盖前一条）。
// 只有选中那几路的定稿译文会发出去；同几路里任何未定稿快照都算「正在说」，用来点亮 typing 指示。
func (c *Chatbox) Feed(stream string, cp contract.Caption) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.streams[stream] {
		return
	}
	switch {
	case !cp.Final:
		if strings.TrimSpace(cp.Text) == "" {
			return
		}
		c.lastPartial = time.Now()
	case cp.Role == contract.CaptionTarget:
		text := clean(cp.Text)
		if text == "" { // 上游有时会给空的定稿译文（这句没译出东西）
			return
		}
		c.queue = append(c.queue, split(text, MaxChars)...)
		if over := len(c.queue) - c.timing.MaxBacklog; c.timing.MaxBacklog > 0 && over > 0 {
			c.queue = c.queue[over:]
			log.Printf("VRChat 聊天框：积压过多，丢弃最早的 %d 段", over)
		}
	default:
		return // 定稿原文：不发，也不算「正在说」
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Close 停止发送：丢掉还没发出的句子，typing 指示亮着就关掉，然后关 socket。幂等。
func (c *Chatbox) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		<-c.done
		return
	}
	c.closed = true
	c.mu.Unlock()
	close(c.stop)
	<-c.done
}

func (c *Chatbox) run() {
	defer close(c.done)
	defer c.conn.Close()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-c.stop:
			if c.typing {
				c.send("/chatbox/typing", false)
			}
			return
		case <-c.wake:
		case <-timer.C:
		}
		timer.Stop()
		if wait := c.step(time.Now()); wait > 0 {
			timer.Reset(wait)
		}
	}
}

// step 做当前该做的事（到点就发一条、按需开关 typing），返回多久后需要再看一次（0 = 等新快照即可）。
func (c *Chatbox) step(now time.Time) time.Duration {
	c.mu.Lock()
	var msg string
	if len(c.queue) > 0 && (c.lastSend.IsZero() || now.Sub(c.lastSend) >= c.timing.MinInterval) {
		msg, c.queue = take(c.queue)
	}
	pending := len(c.queue)
	lastPartial := c.lastPartial
	c.mu.Unlock()

	if msg != "" {
		// b=true：直接发出，不弹键盘；n=false：不播通知音（翻译几秒一条，每条都响会很吵）。
		c.send("/chatbox/input", msg, true, false)
		c.lastSend = now
	}
	// typing 指示：最近还在说，或者还有句子在排队等发，都算「正在输入」；排队清空且静下来才关。
	speaking := !lastPartial.IsZero() && now.Sub(lastPartial) < c.timing.TypingIdle
	if want := speaking || pending > 0; want != c.typing {
		c.send("/chatbox/typing", want)
		c.typing = want
	}

	var wait time.Duration
	if pending > 0 {
		wait = c.lastSend.Add(c.timing.MinInterval).Sub(now)
	}
	if speaking {
		if w := lastPartial.Add(c.timing.TypingIdle).Sub(now); wait <= 0 || w < wait {
			wait = w
		}
	}
	if wait <= 0 && (pending > 0 || speaking) {
		wait = time.Millisecond
	}
	return wait
}

// take 从队首取出一条消息：按顺序把能拼进 MaxChars 的段合在一起。
func take(q []string) (string, []string) {
	msg, i := q[0], 1
	for ; i < len(q); i++ {
		m := join(msg, q[i])
		if units(m) > MaxChars {
			break
		}
		msg = m
	}
	return msg, q[i:]
}

func (c *Chatbox) send(addr string, args ...any) {
	b, err := encodeMessage(addr, args...)
	if err == nil {
		_, err = c.conn.WriteToUDP(b, c.to)
	}
	// 写失败（网络不可达等）不影响以后再发，只记日志。
	switch {
	case err != nil && !c.failing:
		c.failing = true
		if !errors.Is(err, net.ErrClosed) {
			log.Printf("VRChat 聊天框：发送失败：%v", err)
		}
	case err == nil && c.failing:
		c.failing = false
		log.Printf("VRChat 聊天框：发送恢复")
	}
}
