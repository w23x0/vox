package audio

// Linux 实现：用纯 Go 的 PulseAudio 原生协议客户端（github.com/jfreymuth/pulse）。
//
// 为什么走 Pulse 协议而不是 libpipewire 或 pw-*/pactl 命令行：
//   - PipeWire 自带 pipewire-pulse 兼容服务，主流发行版默认都开着；同一套代码在纯 PulseAudio 机器上也能用。
//   - 纯 Go，无 cgo、无外部命令：不用解析命令行输出，也不怕用户机器上缺工具。
//   - "只抓某个程序的声音"在 Pulse 协议里是现成能力：录音流带 direct_on_input = 目标 sink input，
//     服务器就只把那一路播放流的声音送过来（pavucontrol 的单流音量条就是这么实现的）。
//
// 两件要自己操心的事：
//
// 虚拟麦克风只能靠 load-module 让服务器建（null-sink + remap-source 两个模块），模块属于服务器而不是我们的连接，
// 进程崩溃时不会自动消失。所以每个 System 有一个随机的实例标识（owner），同时写进自己的客户端属性和模块参数：
// 清理残留时只卸"主人已经不在线"的模块，别的正在运行的 Vox 建的虚拟麦克风原样保留。
//
// 音频服务器会重启（用户 systemctl --user restart pipewire、升级、崩溃）。连接一断，库里的流全部作废、
// 模块也随服务器消失。System 在后台盯着连接：断了就重连，重连后按 虚拟麦克风 → 播放 → 采集 的顺序
// 把东西重建回来。每路 Capture/Player 通过 Health 报告自己是否正常，上层据此显示"恢复中"或放弃。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

const (
	micSinkName   = "vox_mic_sink" // 虚拟麦克风背后的空设备：我们往里播放声音输出
	micSourceName = "vox_mic"      // 别的软件（Discord 等）选择的输入设备
	// 两个模块的参数里都含 micSinkName（remap 的 master 是它的 monitor），用它识别是不是虚拟麦克风模块。
	moduleMarker = micSinkName
	// ownerProp 同时出现在本实例的客户端属性和虚拟设备属性里，值是实例标识。
	ownerProp = "vox.owner"
)

var ownerRe = regexp.MustCompile(`vox\.owner=([0-9a-f]+)`)

// 连接监视参数。
const (
	pingEvery     = 500 * time.Millisecond
	pingTimeouts  = 3 // 连续这么多次请求超时（服务器卡死而不是退出）也当作断开
	retryFast     = 500 * time.Millisecond
	retrySlow     = 2 * time.Second
	retryFastFor  = 10 * time.Second // 断开后这段时间内快速重试（服务重启通常一两秒），之后放慢
	startTimeout  = 3 * time.Second  // 播放流迟迟等不到服务器的 Started 就当失败
	deadCloseWait = 300 * time.Millisecond
	firstTryWait  = 2 * time.Second // OpenBackground 最多等第一次连接这么久
)

// ErrDisconnected：到音频服务器的连接断了，System 正在后台重连。
var ErrDisconnected = errors.New("audio: sound server disconnected")

// ErrMicInUse：另一个正在运行的 Vox 进程已经建了虚拟麦克风。
var ErrMicInUse = errors.New("audio: virtual microphone is in use by another running Vox")

// healer 是断线后需要在新连接上重建的东西（Capture、Player）。
type healer interface {
	// lost 在连接断开后调用：丢掉旧连接上的流对象，健康状态标为 err。
	lost(err error)
	// reopen 在新连接上重建（已经正常的直接返回 nil）。
	reopen(c *pulse.Client) error
	// check 确认正常的流确实接在该接的设备上，接错了就纠正。见 heal。
	check(c *pulse.Client)
	broken() bool
	order() int // 重建顺序：播放（可能依赖虚拟麦克风）在前，采集在后
}

// System 是到音频服务器的一条连接，两条流水线共用。断线后自动重连。
type System struct {
	pid   string
	owner string

	mu      sync.Mutex
	c       *pulse.Client // nil = 当前断开
	connErr error         // 最近一次断开/连不上的原因
	heals   map[healer]struct{}

	statusFn func()        // 连接状态（连上 ⇄ 断开）变化时的通知，见 OnStatus
	everUp   bool          // 是否连上过：第一次连上时清扫残留虚拟麦克风（只在 Open 和 monitor 里用）
	firstTry chan struct{} // OpenBackground 等第一次连接尝试结束

	micMu      sync.Mutex
	micWanted  bool     // 建过虚拟麦克风：重连后要重建
	micModules []uint32 // 当前连接上本实例加载的模块；为空且 micWanted 表示待重建

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// Open 连接音频服务器，并清理主人已经不在的残留虚拟麦克风。连不上直接返回错误（命令行工具和测试用）。
func Open() (*System, error) {
	s := newSystem()
	c, err := s.dial()
	if err != nil {
		return nil, fmt.Errorf("audio: connect to sound server: %w", err)
	}
	s.c, s.everUp = c, true
	_ = s.sweepMic(c) // 别的实例在用就留着；列表失败也不影响使用
	close(s.firstTry)
	go s.monitor()
	return s, nil
}

// OpenBackground 和 Open 一样，但连不上音频服务器不算错误：返回的 System 处于断开状态
// （各方法返回 ErrDisconnected，Status 说明原因），后台按断线重连的节奏一直试，连上后照常工作。
// 桌面 App 用它：音频服务没起来（或起得比 App 晚）时界面照样出来，只是提示"音频服务不可用"。
//
// 第一次连接在后台进行，这里最多等 firstTryWait：本地 socket 一般瞬间就有结果，
// 而指向不可达主机的 PULSE_SERVER 可能卡很久，不能让它拖住窗口出现。
func OpenBackground() *System {
	s := newSystem()
	s.connErr = errors.New("connecting")
	go s.monitor()
	select {
	case <-s.firstTry:
	case <-time.After(firstTryWait):
	}
	return s
}

func newSystem() *System {
	return &System{
		pid:      strconv.Itoa(os.Getpid()),
		owner:    newOwnerID(),
		heals:    map[healer]struct{}{},
		firstTry: make(chan struct{}),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Status 返回 nil 表示已连上音频服务器；否则是连不上/断开的原因，System 正在后台重连。
func (s *System) Status() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return fmt.Errorf("%w: %v", ErrDisconnected, s.connErr)
	}
	return nil
}

// OnStatus 设置连接状态变化（连上 ⇄ 断开）时的通知。fn 在后台线程里被调用，必须立即返回；
// 收到通知后用 Status 读当前状态。
func (s *System) OnStatus(fn func()) {
	s.mu.Lock()
	s.statusFn = fn
	s.mu.Unlock()
}

func (s *System) notifyStatus() {
	s.mu.Lock()
	fn := s.statusFn
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func newOwnerID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *System) dial() (*pulse.Client, error) {
	c, err := pulse.NewClient(pulse.ClientApplicationName("Vox"), pulse.ClientApplicationIconName("audio-input-microphone"))
	if err != nil {
		return nil, err
	}
	// 把实例标识挂到客户端属性上：别的 Vox 看到带这个标识的虚拟设备时，能据此知道主人还在线。
	// Mode 2 = PA_UPDATE_REPLACE（同名键覆盖）。
	err = c.RawRequest(&proto.UpdateClientProplist{Mode: 2, Properties: proto.PropList{ownerProp: proto.PropListString(s.owner)}}, nil)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("set client properties: %w", err)
	}
	return c, nil
}

// Close 卸载本实例创建的虚拟设备并断开连接（幂等）。之后不能再使用 s。
func (s *System) Close() { s.closeOnce.Do(s.close) }

func (s *System) close() {
	close(s.stop)
	<-s.done
	s.mu.Lock()
	c := s.c
	s.c = nil
	s.connErr = errors.New("closed")
	s.mu.Unlock()
	if c == nil {
		return
	}
	s.micMu.Lock()
	s.unloadOwn(c)
	s.micModules = nil
	s.micWanted = false
	s.micMu.Unlock()
	c.Close()
}

// client 返回当前连接；断开期间返回 ErrDisconnected。
func (s *System) client() (*pulse.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil, fmt.Errorf("%w: %v", ErrDisconnected, s.connErr)
	}
	return s.c, nil
}

func (s *System) register(h healer) {
	s.mu.Lock()
	s.heals[h] = struct{}{}
	s.mu.Unlock()
}

func (s *System) unregister(h healer) {
	s.mu.Lock()
	delete(s.heals, h)
	s.mu.Unlock()
}

// isServerError：服务器明确回了错误码（说明连接本身是活的）。
func isServerError(err error) bool {
	var pe proto.Error
	return errors.As(err, &pe)
}

// monitor 是后台的连接看护循环：定时 ping；断了就重连；连着的时候把还没恢复的东西补回来。
func (s *System) monitor() {
	defer close(s.done)
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	timeouts := 0
	downSince, nextTry := time.Now(), time.Time{}
	first := true // 第一轮不等 tick：OpenBackground 启动时还没连过，立刻试
	for {
		if first {
			first = false
		} else {
			select {
			case <-s.stop:
				return
			case <-t.C:
			}
		}
		s.mu.Lock()
		c := s.c
		s.mu.Unlock()

		if c != nil {
			err := c.RawRequest(&proto.GetServerInfo{}, &proto.GetServerInfoReply{})
			switch {
			case err == nil || isServerError(err):
				timeouts = 0
				s.heal(c)
				continue
			case errors.Is(err, context.DeadlineExceeded):
				if timeouts++; timeouts < pingTimeouts {
					continue
				}
			}
			s.drop(c, err)
			downSince, nextTry = time.Now(), time.Time{}
		}

		if time.Now().Before(nextTry) {
			continue
		}
		nc, err := s.dial()
		if err != nil {
			wait := retryFast
			if time.Since(downSince) > retryFastFor {
				wait = retrySlow
			}
			nextTry = time.Now().Add(wait)
			s.mu.Lock()
			s.connErr = err
			s.mu.Unlock()
			s.closeFirstTry()
			continue
		}
		// 启动时没连上的，补上 Open 里那次残留清扫。要在把连接交出去之前做：
		// sweepMic 也会卸掉本实例的模块，交出去之后再扫可能把刚建好的虚拟麦克风拆掉。
		// everUp 只在本 goroutine 里读写（Open 在启动 monitor 之前设置），不用加锁。
		if !s.everUp {
			_ = s.sweepMic(nc)
			s.everUp = true
		}
		s.mu.Lock()
		s.c, s.connErr = nc, nil
		s.mu.Unlock()
		s.closeFirstTry()
		timeouts = 0
		s.notifyStatus()
		s.heal(nc)
	}
}

func (s *System) closeFirstTry() {
	select {
	case <-s.firstTry:
	default:
		close(s.firstTry)
	}
}

// drop 放弃一条坏掉的连接，通知所有流它们已经中断。
func (s *System) drop(c *pulse.Client, cause error) {
	// 先关 socket：服务器卡死时让库的读循环退出，之后在这条连接上的请求都会立刻失败而不是等超时。
	c.Close()
	s.mu.Lock()
	if s.c == c {
		s.c = nil
	}
	s.connErr = cause
	hs := make([]healer, 0, len(s.heals))
	for h := range s.heals {
		hs = append(hs, h)
	}
	s.mu.Unlock()

	s.micMu.Lock()
	s.micModules = nil // 模块随服务器重启而消失；若服务器其实还在，重连后的清扫会把它们卸掉再重建
	s.micMu.Unlock()

	err := fmt.Errorf("%w: %v", ErrDisconnected, cause)
	for _, h := range hs {
		h.lost(err)
	}
	s.notifyStatus()
}

// heal 在连接 c 上重建还没恢复的东西：先虚拟麦克风，再播放，最后采集。失败的下一轮再试。
//
// 已经正常的流也要看一眼接线：流是我们建的，但"接到哪个设备"是会话管理器（wireplumber）决定的。
// 服务刚重启时我们往往比 wireplumber 先连上，这时建的流可能被接到默认设备上（往虚拟麦克风播的声音输出
// 跑进了扬声器）、或者干脆没接上（按程序采集收不到声音）。所以每轮都核对一次，接错就挪回去、没接上就重建。
func (s *System) heal(c *pulse.Client) {
	s.micMu.Lock()
	if s.micWanted && len(s.micModules) == 0 {
		_ = s.createMic(c) // 失败时依赖它的 Player 也会失败，由 Player 报告
	}
	s.micMu.Unlock()

	s.mu.Lock()
	var todo, ok []healer
	for h := range s.heals {
		if h.broken() {
			todo = append(todo, h)
		} else {
			ok = append(ok, h)
		}
	}
	s.mu.Unlock()
	sort.Slice(todo, func(i, j int) bool { return todo[i].order() < todo[j].order() })
	for _, h := range todo {
		_ = h.reopen(c)
	}
	for _, h := range ok {
		h.check(c)
	}
}

// --- 虚拟麦克风 ---

func liveOwners(c *pulse.Client) (map[string]bool, error) {
	var cl proto.GetClientInfoListReply
	if err := c.RawRequest(&proto.GetClientInfoList{}, &cl); err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, ci := range cl {
		if o := prop(ci.Properties, ownerProp); o != "" {
			live[o] = true
		}
	}
	return live, nil
}

func moduleOwner(args string) string {
	if m := ownerRe.FindStringSubmatch(args); m != nil {
		return m[1]
	}
	return ""
}

// sweepMic 清理虚拟麦克风模块：主人已经不在线的（上次崩溃的残留、旧版本留下的无标识模块）
// 和本实例自己的（上一条连接上建的）都卸掉；别的在线实例的原样保留，并返回 ErrMicInUse。
func (s *System) sweepMic(c *pulse.Client) error {
	var mods proto.GetModuleInfoListReply
	if err := c.RawRequest(&proto.GetModuleInfoList{}, &mods); err != nil {
		return err
	}
	var live map[string]bool
	inUse := false
	for i := len(mods) - 1; i >= 0; i-- { // 倒序：先拆 remap-source（它依赖 null-sink 的 monitor）
		m := mods[i]
		if !strings.Contains(m.ModuleArgs, moduleMarker) {
			continue
		}
		if o := moduleOwner(m.ModuleArgs); o != "" && o != s.owner {
			if live == nil {
				var err error
				if live, err = liveOwners(c); err != nil {
					return err
				}
			}
			if live[o] {
				inUse = true
				continue
			}
		}
		_ = c.RawRequest(&proto.UnloadModule{ModuleIndex: m.ModuleIndex}, nil)
	}
	if inUse {
		return ErrMicInUse
	}
	return nil
}

// unloadOwn 卸掉本实例建的所有虚拟麦克风模块（按标识找，不依赖记下的模块号）。
func (s *System) unloadOwn(c *pulse.Client) {
	var mods proto.GetModuleInfoListReply
	if err := c.RawRequest(&proto.GetModuleInfoList{}, &mods); err != nil {
		return
	}
	for i := len(mods) - 1; i >= 0; i-- {
		if strings.Contains(mods[i].ModuleArgs, moduleMarker) && moduleOwner(mods[i].ModuleArgs) == s.owner {
			_ = c.RawRequest(&proto.UnloadModule{ModuleIndex: mods[i].ModuleIndex}, nil)
		}
	}
}

// createMic 在连接 c 上建虚拟麦克风。调用方持有 micMu。
func (s *System) createMic(c *pulse.Client) error {
	if err := s.sweepMic(c); err != nil {
		return fmt.Errorf("audio: create virtual microphone: %w", err)
	}
	// 嵌套引号：外层单引号是模块参数的值，里面是一条 proplist，description 带空格所以再套双引号。
	sinkArgs := fmt.Sprintf(`sink_name=%s channels=1 channel_map=mono sink_properties='device.description="%s" %s=%s'`,
		micSinkName, "Vox 内部（无需选择）", ownerProp, s.owner)
	srcArgs := fmt.Sprintf(`source_name=%s master=%s.monitor channels=1 channel_map=mono source_properties='device.description="%s" %s=%s'`,
		micSourceName, micSinkName, "Vox 虚拟麦克风", ownerProp, s.owner)
	for _, m := range []proto.LoadModule{{Name: "module-null-sink", Args: sinkArgs}, {Name: "module-remap-source", Args: srcArgs}} {
		var r proto.LoadModuleReply
		if err := c.RawRequest(&m, &r); err != nil {
			for i := len(s.micModules) - 1; i >= 0; i-- {
				_ = c.RawRequest(&proto.UnloadModule{ModuleIndex: s.micModules[i]}, nil)
			}
			s.micModules = nil
			return fmt.Errorf("audio: create virtual microphone (%s): %w", m.Name, err)
		}
		s.micModules = append(s.micModules, r.ModuleIndex)
	}
	return nil
}

// VirtualMic 确保虚拟麦克风存在，返回应该往里播放的设备名（传给 Play）。
// 虚拟麦克风一旦建好就保留到 Close（音频服务器重启后会自动重建），这样用户在 Discord 里选好它之后，
// 停止/重开翻译不会让设备消失。另一个在线的 Vox 已经建了虚拟麦克风时返回 ErrMicInUse。
func (s *System) VirtualMic() (string, error) {
	s.micMu.Lock()
	defer s.micMu.Unlock()
	if len(s.micModules) > 0 {
		return micSinkName, nil
	}
	c, err := s.client()
	if err != nil {
		return "", err
	}
	if err := s.createMic(c); err != nil {
		return "", err
	}
	s.micWanted = true
	return micSinkName, nil
}

func (s *System) micReady() bool {
	s.micMu.Lock()
	defer s.micMu.Unlock()
	return len(s.micModules) > 0
}

// --- 列表 ---

func prop(p proto.PropList, key string) string {
	if e, ok := p[key]; ok {
		if v := e.String(); v != "<not a string>" {
			return v
		}
	}
	return ""
}

// Microphones 列出可用的输入设备（排除各输出设备的 monitor 和我们自己的虚拟麦克风）。
func (s *System) Microphones() ([]Device, error) {
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	var srcs proto.GetSourceInfoListReply
	if err := c.RawRequest(&proto.GetSourceInfoList{}, &srcs); err != nil {
		return nil, fmt.Errorf("audio: list sources: %w", err)
	}
	var server proto.GetServerInfoReply
	_ = c.RawRequest(&proto.GetServerInfo{}, &server)

	var out []Device
	for _, src := range srcs {
		// 库里这个字段名有误导：对 source 而言它是"我是哪个 sink 的 monitor"，普通输入设备为 Undefined。
		if src.MonitorSourceIndex != proto.Undefined || prop(src.Properties, "device.class") == "monitor" {
			continue
		}
		if src.SourceName == micSourceName {
			continue
		}
		name := prop(src.Properties, "device.description")
		if name == "" {
			name = src.SourceName
		}
		out = append(out, Device{ID: src.SourceName, Name: name, Default: src.SourceName == server.DefaultSourceName})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Default && !out[j].Default })
	return out, nil
}

// stream 是一路播放流（sink input）里我们关心的字段。
type stream struct {
	index   uint32
	program Program
	corked  bool
}

func (s *System) streams(c *pulse.Client) ([]stream, error) {
	var sis proto.GetSinkInputInfoListReply
	if err := c.RawRequest(&proto.GetSinkInputInfoList{}, &sis); err != nil {
		return nil, fmt.Errorf("audio: list playback streams: %w", err)
	}
	var out []stream
	for _, si := range sis {
		p := si.Properties
		if prop(p, "application.process.id") == s.pid {
			continue // 我们自己的声音输出播放流，抓它会形成回环
		}
		name := prop(p, "application.name")
		id := prop(p, "application.process.binary")
		if id == "" {
			id = name
		}
		if id == "" {
			continue
		}
		if name == "" {
			name = id
		}
		detail := prop(p, "media.name")
		if detail == "" {
			detail = si.MediaName
		}
		out = append(out, stream{index: si.SinkInputIndex, corked: si.Corked, program: Program{ID: id, Name: name, Detail: detail}})
	}
	return out, nil
}

// Programs 列出当前有播放流的程序（按程序归并，正在出声的排前面）。
func (s *System) Programs() ([]Program, error) {
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	sts, err := s.streams(c)
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	active := map[string]bool{}
	var out []Program
	for _, st := range sts {
		if !st.corked {
			active[st.program.ID] = true
		}
		if i, ok := seen[st.program.ID]; ok {
			if !st.corked {
				out[i].Detail = st.program.Detail // 同一程序多路流时，展示正在播的那一路
			}
			continue
		}
		seen[st.program.ID] = len(out)
		out = append(out, st.program)
	}
	sort.SliceStable(out, func(i, j int) bool { return active[out[i].ID] && !active[out[j].ID] })
	return out, nil
}

// --- 健康状态 ---

// health 记录一路流是否正常，并在正常/中断之间切换时通知订阅者。
type health struct {
	hmu sync.Mutex
	err error
	fn  func()
}

// Health 返回 nil 表示正常；否则是中断原因（音频服务断开等），System 正在后台自动恢复。
func (h *health) Health() error {
	h.hmu.Lock()
	defer h.hmu.Unlock()
	return h.err
}

// OnHealth 设置状态变化（正常 ⇄ 中断）时的通知。fn 在音频后台线程里被调用，必须立即返回；
// 收到通知后用 Health 读当前状态。
func (h *health) OnHealth(fn func()) {
	h.hmu.Lock()
	h.fn = fn
	h.hmu.Unlock()
}

func (h *health) setHealth(err error) {
	h.hmu.Lock()
	changed := (h.err == nil) != (err == nil)
	h.err = err
	fn := h.fn
	h.hmu.Unlock()
	if changed && fn != nil {
		fn()
	}
}

func (h *health) broken() bool { return h.Health() != nil }

// --- 采集 ---

// Capture 是一路正在进行的采集。音频服务器重启后会自动重新挂上。
type Capture struct {
	health
	s       *System
	rate    int
	onData  func([]byte)
	device  string // CaptureDevice：设备名（空 = 默认输入）
	program string // CaptureProgram：程序 ID

	mu       sync.Mutex
	rec      *pulse.RecordStream
	recTag   string // 写在录音流属性里的标识，用来在 source output 列表里找到它（库不暴露它的序号）
	cur      uint32 // 跟随程序时，当前录的是哪一路 sink input
	unlinked int    // 连续几轮发现录音流没接上
	closed   bool

	stop chan struct{}
	done chan struct{}
	once sync.Once
}

const streamTagProp = "vox.stream"

var streamSeq atomic.Uint64

// pcmWriter 把录音回调适配成 pulse.Writer。
type pcmWriter func([]byte)

func (w pcmWriter) Write(p []byte) (int, error) {
	// 回调跑在协议库的读循环里，p 可能被复用；拷贝一份再交出去。
	w(append([]byte(nil), p...))
	return len(p), nil
}
func (pcmWriter) Format() byte { return proto.FormatInt16LE }

func (c *Capture) order() int { return 1 }

// open 在连接 cl 上开录音流。调用方持有 c.mu。
func (c *Capture) open(cl *pulse.Client, opt pulse.RecordOption) error {
	// 选项顺序有讲究：Latency 依据前面设好的采样率和声道数换算字节数。
	// 20ms 一片，与内核按 20ms/帧设计的输入队列一致。
	tag := strconv.FormatUint(streamSeq.Add(1), 10)
	rec, err := cl.NewRecord(pcmWriter(c.onData), pulse.RecordMono, pulse.RecordSampleRate(c.rate),
		pulse.RecordLatency(0.02), pulse.RecordMediaName("Vox 采集"), opt,
		pulse.RecordRawOption(func(r *proto.CreateRecordStream) { r.Properties[streamTagProp] = proto.PropListString(tag) }))
	if err != nil {
		return err
	}
	rec.Start()
	// 库的 RecordStream.Start 不加锁地写流状态，而断线时库的读循环会在锁里再写一次。
	// 补一次请求：它的应答要经过库内部的应答锁，给读循环建立起"先于"关系，免得两边写同一个字段成为数据竞争。
	_ = cl.RawRequest(&proto.GetServerInfo{}, &proto.GetServerInfoReply{})
	c.rec, c.recTag, c.unlinked = rec, tag, 0
	return nil
}

// unlinkedLimit：录音流连续这么多轮（每轮 pingEvery）都没接上任何设备，就关掉重建。
const unlinkedLimit = 3

func (c *Capture) check(cl *pulse.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.rec == nil {
		return
	}
	var outs proto.GetSourceOutputInfoListReply
	if cl.RawRequest(&proto.GetSourceOutputInfoList{}, &outs) != nil {
		return
	}
	var mine *proto.GetSourceOutputInfoReply
	for _, o := range outs {
		if prop(o.Properties, streamTagProp) == c.recTag && prop(o.Properties, "application.process.id") == c.s.pid {
			mine = o
			break
		}
	}
	if mine == nil {
		return
	}
	if mine.SourceIndex == proto.Undefined {
		if c.unlinked++; c.unlinked >= unlinkedLimit {
			// 重建：设备采集直接重开；按程序采集清掉当前目标，下一次 follow 会重新挂上
			c.closeRec()
			c.cur = proto.Undefined
			if c.program == "" {
				_ = c.openDevice(cl)
			}
		}
		return
	}
	c.unlinked = 0
	if c.device == "" || c.program != "" {
		return // 默认输入跟随系统设置；按程序采集的来源由服务器按目标流决定
	}
	var src proto.GetSourceInfoReply
	if cl.RawRequest(&proto.GetSourceInfo{SourceIndex: proto.Undefined, SourceName: c.device}, &src) != nil {
		return
	}
	if mine.SourceIndex != src.SourceIndex {
		_ = cl.RawRequest(&proto.MoveSourceOutput{SourceOutputIndex: mine.SourceOutpuIndex, DeviceIndex: src.SourceIndex}, nil)
	}
}

func (c *Capture) closeRec() {
	if c.rec != nil {
		c.rec.Close() // 录音流的 Close 只是一次请求 + 删表项，连接已断时也会立刻返回
		c.rec = nil
	}
}

func (c *Capture) openDevice(cl *pulse.Client) error {
	err := c.open(cl, pulse.RecordRawOption(func(r *proto.CreateRecordStream) {
		r.SourceIndex = proto.Undefined
		r.SourceName = c.device
	}))
	if err != nil {
		return fmt.Errorf("audio: capture %q: %w", c.device, err)
	}
	return nil
}

func (c *Capture) lost(err error) {
	c.mu.Lock()
	// 连接已断：只丢掉引用，不调 Close。库的读循环可能正在给这路流写断线状态，这时去读它是数据竞争；
	// 流对象随旧连接一起被回收。
	c.rec = nil
	c.cur = proto.Undefined
	c.mu.Unlock()
	c.setHealth(err)
}

func (c *Capture) reopen(cl *pulse.Client) error {
	var err error
	if c.program != "" {
		err = c.follow(cl)
	} else {
		c.mu.Lock()
		if !c.closed && c.rec == nil {
			err = c.openDevice(cl)
		}
		c.mu.Unlock()
	}
	if err != nil {
		c.setHealth(err)
		return err
	}
	c.setHealth(nil)
	return nil
}

// Close 停止采集（幂等）。返回后不会再有 onData 回调。
func (c *Capture) Close() {
	c.once.Do(func() {
		close(c.stop)
		<-c.done
		c.s.unregister(c)
		c.mu.Lock()
		c.closed = true
		c.closeRec()
		c.mu.Unlock()
	})
}

// CaptureDevice 从指定输入设备采集 rate Hz 单声道 PCM。onData 在音频线程里被调用，必须立即返回。
func (s *System) CaptureDevice(id string, rate int, onData func([]byte)) (*Capture, error) {
	c := &Capture{s: s, rate: rate, onData: onData, device: id, cur: proto.Undefined, stop: make(chan struct{}), done: make(chan struct{})}
	close(c.done) // 设备采集没有后台跟随循环
	s.register(c) // 先登记再打开：打开之后才断线也能被 lost 收到
	cl, err := s.client()
	if err == nil {
		c.mu.Lock()
		err = c.openDevice(cl)
		c.mu.Unlock()
	}
	if err != nil {
		s.unregister(c)
		return nil, err
	}
	return c, nil
}

// ErrNoProgram：指定的程序当前没有播放流。
var ErrNoProgram = errors.New("audio: program is not playing anything")

// CaptureProgram 只采集某个程序自己的声音。
//
// 浏览器等程序暂停后会销毁播放流、恢复时再建一路新的，所以这里不是录一次就完：
// 后台每秒看一眼该程序的播放流，目标变了就重新挂上去。程序暂时没有流时 onData 不会被调用，
// 调用方需要自己决定要不要补静音。
func (s *System) CaptureProgram(id string, rate int, onData func([]byte)) (*Capture, error) {
	c := &Capture{s: s, rate: rate, onData: onData, program: id, cur: proto.Undefined, stop: make(chan struct{}), done: make(chan struct{})}
	s.register(c)
	cl, err := s.client()
	if err == nil {
		err = c.follow(cl)
	}
	if err == nil && c.cur == proto.Undefined {
		err = fmt.Errorf("%w: %s", ErrNoProgram, id)
	}
	if err != nil {
		s.unregister(c)
		c.mu.Lock()
		c.closeRec()
		c.mu.Unlock()
		return nil, err
	}
	go func() {
		defer close(c.done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-c.stop:
				return
			case <-t.C:
				// 断线期间拿不到连接就等下一轮；列表偶尔失败也一样
				if cl, err := s.client(); err == nil {
					_ = c.follow(cl)
				}
			}
		}
	}()
	return c, nil
}

// follow 选出该程序当前最合适的一路流（优先正在出声的、其次最新的），必要时切换录音目标。
func (c *Capture) follow(cl *pulse.Client) error {
	sts, err := c.s.streams(cl)
	if err != nil {
		return err
	}
	target := uint32(proto.Undefined)
	targetCorked := true
	for _, st := range sts {
		if st.program.ID != c.program {
			continue
		}
		better := target == proto.Undefined ||
			(targetCorked && !st.corked) ||
			(targetCorked == st.corked && st.index > target)
		if better {
			target, targetCorked = st.index, st.corked
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || target == c.cur {
		return nil
	}
	c.closeRec()
	c.cur = proto.Undefined
	if target == proto.Undefined {
		return nil
	}
	if err := c.open(cl, pulse.RecordRawOption(func(r *proto.CreateRecordStream) { r.DirectOnInputIndex = target })); err != nil {
		return fmt.Errorf("audio: capture program %q: %w", c.program, err)
	}
	c.cur = target
	return nil
}

// --- 播放 ---

// Player 播放 rate Hz 单声道 PCM。音频服务器重启后会自动重新打开。
type Player struct {
	health
	s    *System
	buf  *Buffer
	sink string
	rate int
	name string

	mu     sync.Mutex
	stream *pulse.PlaybackStream
	closed bool
}

// Write 送入待播放的 PCM（不阻塞）。中断期间直接丢弃：恢复后不该把积压的旧声音拖着播出来。
func (p *Player) Write(pcm []byte) {
	if p.Health() != nil {
		return
	}
	p.buf.Write(pcm)
}

// Clear 丢掉还没播出去的部分。
func (p *Player) Clear() { p.buf.Clear() }

// Close 停止播放（幂等）。
func (p *Player) Close() {
	p.s.unregister(p)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.stream != nil {
		closePlayback(p.stream)
		p.stream = nil
	}
}

func (p *Player) order() int { return 0 }

// open 在连接 c 上开播放流。调用方持有 p.mu。
func (p *Player) open(c *pulse.Client) error {
	opts := []pulse.PlaybackOption{pulse.PlaybackMono, pulse.PlaybackSampleRate(p.rate), pulse.PlaybackLatency(0.1), pulse.PlaybackMediaName(p.name)}
	if p.sink != "" {
		dev, err := c.SinkByID(p.sink)
		if err != nil {
			return fmt.Errorf("audio: output device %q: %w", p.sink, err)
		}
		opts = append(opts, pulse.PlaybackSink(dev))
	}
	st, err := c.NewPlayback(pulse.NewReader(p.buf, proto.FormatInt16LE), opts...)
	if err != nil {
		return fmt.Errorf("audio: open playback: %w", err)
	}
	// 库的 Start 要等服务器回 Started，连接恰好在这时断掉会永远等下去，所以加个期限。
	started := make(chan struct{})
	go func() { st.Start(); close(started) }()
	select {
	case <-started:
	case <-time.After(startTimeout):
		closePlayback(st)
		return errors.New("audio: open playback: server did not start the stream")
	}
	p.stream = st
	return nil
}

// check：指定了输出设备（虚拟麦克风、命令行给的设备）时，确认确实接在它上面，被接到别处就挪回来。
// 没指定设备的跟随系统默认输出，用户在系统里把它挪到哪都尊重。
func (p *Player) check(c *pulse.Client) {
	if p.sink == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.stream == nil {
		return
	}
	var si proto.GetSinkInputInfoReply
	if c.RawRequest(&proto.GetSinkInputInfo{SinkInputIndex: p.stream.StreamInputIndex()}, &si) != nil {
		return
	}
	var sk proto.GetSinkInfoReply
	if c.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined, SinkName: p.sink}, &sk) != nil {
		return
	}
	if si.SinkIndex != sk.SinkIndex {
		_ = c.RawRequest(&proto.MoveSinkInput{SinkInputIndex: si.SinkInputIndex, DeviceIndex: sk.SinkIndex}, nil)
	}
}

func (p *Player) lost(err error) {
	p.mu.Lock()
	if p.stream != nil {
		closePlayback(p.stream)
		p.stream = nil
	}
	p.mu.Unlock()
	p.setHealth(err)
	p.buf.Clear()
}

func (p *Player) reopen(c *pulse.Client) error {
	p.mu.Lock()
	var err error
	if !p.closed && p.stream == nil {
		p.buf.Clear()
		if p.sink == micSinkName && !p.s.micReady() {
			// 没重建成自己的虚拟麦克风（比如断线期间被另一个 Vox 占了名字）时不能播进去：那是别人的设备。
			err = errors.New("audio: virtual microphone is not available")
		} else {
			err = p.open(c)
		}
	}
	p.mu.Unlock()
	p.setHealth(err)
	return err
}

// closePlayback 关掉一路播放流，连接已断时也安全。
//
// 库在读到 EOF 时会在自己的读循环里关闭流内部的 channel（并标记 serverLost），
// 而 PlaybackStream.Close 也会关同一个 channel——两边撞上就是 double close，读循环那边 panic 会带崩整个进程。
// 所以先用一次请求探一下连接：已经断了就等库把收尾做完（Closed() 变真）；
// 等不到说明不是 EOF 断开（比如是我们自己关的 socket），库不会再碰这路流，这时再自己 Close 也安全。
func closePlayback(st *pulse.PlaybackStream) {
	if _, err := st.Volume(); err != nil && !isServerError(err) {
		for deadline := time.Now().Add(deadCloseWait); !st.Closed() && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	}
	st.Close()
}

// Play 打开一路播放流。sink 为空表示系统默认输出设备（会跟随用户在系统里切换耳机）。
func (s *System) Play(sink string, rate int, name string) (*Player, error) {
	// 上限 60 秒：正常情况下声音输出几乎是边到边播，这只是防止异常时内存和延迟无限增长。
	p := &Player{s: s, buf: NewBuffer(rate * 2 * 60), sink: sink, rate: rate, name: name}
	s.register(p) // 先登记再打开：打开之后才断线也能被 lost 收到
	c, err := s.client()
	if err == nil {
		p.mu.Lock()
		err = p.open(c)
		p.mu.Unlock()
	}
	if err != nil {
		s.unregister(p)
		return nil, err
	}
	return p, nil
}
