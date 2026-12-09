package pluginapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// 插件的声音输入：插件连上 /v1/plugin/input?name=<名字> 后，界面里流水线的输入下拉框多出「插件：<名字>」。
// 选中它的流水线开始时，外壳给插件发 start（告诉它要什么采样率），插件就按这个格式发 PCM；流水线停时发 stop。
// 插件断开期间流水线照常跑（报「恢复中」，和音频服务断开一样，等太久才放弃）；同名插件重连回来会再收到 start。

// InputPrefix 是插件输入在流水线设置里的 ID 前缀（pipeline.Config.Program / Mic 填 "plugin:<名字>"）。
const InputPrefix = "plugin:"

// ErrInputBusy 是同一个插件输入已经被另一条流水线用着。
var ErrInputBusy = errors.New("这个插件输入正被另一条流水线使用")

// Inputs 是插件声音输入的登记处。零值可用。
type Inputs struct {
	mu       sync.Mutex
	conns    map[string]*inputConn // 连着的插件，按名字
	users    map[string]*Source    // 正在用某个输入的流水线（每个输入至多一条）
	onChange func()
}

// OnChange 设置插件输入增减时的回调（开始使用前设一次）。不持锁调用。
func (in *Inputs) OnChange(f func()) { in.onChange = f }

// Names 返回连着的插件输入（排好序）。
func (in *Inputs) Names() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make([]string, 0, len(in.conns))
	for n := range in.conns {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Source 是流水线手里的一个插件输入，满足 pipeline.Source。
type Source struct {
	in       *Inputs
	name     string
	rate     int
	onData   func([]byte)
	mu       sync.Mutex
	onHealth func()
}

// Open 给流水线打开名为 name 的插件输入：要 rate Hz 的 16 位单声道 PCM，收到的数据交给 onData（不能阻塞）。
// 插件没连上、或这个输入已被别的流水线用着时返回错误。
func (in *Inputs) Open(name string, rate int, onData func([]byte)) (*Source, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	c := in.conns[name]
	if c == nil {
		return nil, fmt.Errorf("插件输入「%s」没有连上", name)
	}
	if in.users[name] != nil {
		return nil, ErrInputBusy
	}
	if in.users == nil {
		in.users = map[string]*Source{}
	}
	s := &Source{in: in, name: name, rate: rate, onData: onData}
	in.users[name] = s
	c.control(startMsg(rate))
	return s, nil
}

// Health 返回 nil 表示插件连着；否则是断开的原因。
func (s *Source) Health() error {
	s.in.mu.Lock()
	defer s.in.mu.Unlock()
	if s.in.conns[s.name] == nil {
		return fmt.Errorf("插件输入「%s」断开了，等它重新连上", s.name)
	}
	return nil
}

// OnHealth 设置连上 ⇄ 断开时的通知（立即返回，之后用 Health 读状态）。
func (s *Source) OnHealth(f func()) {
	s.mu.Lock()
	s.onHealth = f
	s.mu.Unlock()
}

func (s *Source) kick() {
	s.mu.Lock()
	f := s.onHealth
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

// Close 放掉这个输入：插件还连着的话发 stop。幂等。
func (s *Source) Close() {
	s.in.mu.Lock()
	defer s.in.mu.Unlock()
	if s.in.users[s.name] != s {
		return
	}
	delete(s.in.users, s.name)
	if c := s.in.conns[s.name]; c != nil {
		c.control(map[string]any{"type": "stop"})
	}
}

func startMsg(rate int) map[string]any {
	return map[string]any{"type": "start", "codec": "pcm16", "rate": rate, "channels": 1}
}

// inputConn 是一个连着的插件输入。
type inputConn struct {
	ctl chan map[string]any // 发给插件的控制消息；满了说明插件不读，断开它
}

// control 不阻塞地排一条控制消息。调用方持有 Inputs.mu。
func (c *inputConn) control(m map[string]any) {
	select {
	case c.ctl <- m:
	default:
	}
}

// serve 处理 GET /v1/plugin/input?name=<名字>。
func (in *Inputs) serve(w http.ResponseWriter, r *http.Request, accept *websocket.AcceptOptions) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if err := checkName(name); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	in.mu.Lock()
	_, taken := in.conns[name]
	in.mu.Unlock()
	if taken {
		jsonError(w, http.StatusConflict, fmt.Sprintf("插件输入「%s」已经连着一个", name))
		return
	}
	ws, err := websocket.Accept(w, r, accept)
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	c := &inputConn{ctl: make(chan map[string]any, 16)}
	in.mu.Lock()
	if _, taken := in.conns[name]; taken { // 两个同名的同时连上
		in.mu.Unlock()
		ws.Close(websocket.StatusPolicyViolation, "name taken")
		return
	}
	if in.conns == nil {
		in.conns = map[string]*inputConn{}
	}
	in.conns[name] = c
	user := in.users[name]
	if user != nil { // 断开重连：流水线还在等它
		c.control(startMsg(user.rate))
	}
	in.mu.Unlock()
	if user != nil {
		user.kick()
	}
	in.changed()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-c.ctl:
				b, _ := json.Marshal(m)
				wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
				err := ws.Write(wctx, websocket.MessageText, b)
				wcancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	err = in.read(ctx, ws, name)
	cancel()
	in.mu.Lock()
	delete(in.conns, name)
	user = in.users[name]
	in.mu.Unlock()
	if user != nil {
		user.kick()
	}
	in.changed()
	if err != nil {
		ws.Close(websocket.StatusUnsupportedData, truncate(err.Error()))
	} else {
		ws.Close(websocket.StatusNormalClosure, "")
	}
}

// read 收插件发来的 PCM（二进制消息）。还没 start、或已经 stop 时到的数据直接丢掉（stop 前后的几片是正常的竞争）。
// 文本消息目前没有定义，收到就报错断开。
func (in *Inputs) read(ctx context.Context, ws *websocket.Conn, name string) error {
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			return nil // 插件断开或流水线那边关了连接
		}
		if typ != websocket.MessageBinary {
			return errors.New("input: only binary pcm16 messages are accepted")
		}
		if len(b)%2 != 0 {
			return errors.New("input: pcm16 message has an odd number of bytes")
		}
		in.mu.Lock()
		user := in.users[name]
		in.mu.Unlock()
		if user != nil && len(b) > 0 {
			user.onData(b)
		}
	}
}

func (in *Inputs) changed() {
	if in.onChange != nil {
		in.onChange()
	}
}

// checkName 检查插件给自己起的名字：非空、不长、不带控制字符。
func checkName(name string) error {
	if name == "" {
		return errors.New("缺少 name 参数（插件的名字，显示给用户看）")
	}
	if len([]rune(name)) > 40 {
		return errors.New("name 太长（最多 40 个字）")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("name 里不能有控制字符")
		}
	}
	return nil
}
