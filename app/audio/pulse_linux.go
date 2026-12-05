package audio

// Linux 实现：用纯 Go 的 PulseAudio 原生协议客户端（github.com/jfreymuth/pulse）。
//
// 为什么走 Pulse 协议而不是 libpipewire 或 pw-*/pactl 命令行：
//   - PipeWire 自带 pipewire-pulse 兼容服务，主流发行版默认都开着；同一套代码在纯 PulseAudio 机器上也能用。
//   - 纯 Go，无 cgo、无外部命令：不用解析命令行输出，也不怕用户机器上缺工具。
//   - "只抓某个程序的声音"在 Pulse 协议里是现成能力：录音流带 direct_on_input = 目标 sink input，
//     服务器就只把那一路播放流的声音送过来（pavucontrol 的单流音量条就是这么实现的）。
//
// 代价：虚拟麦克风只能靠 load-module 让服务器建（null-sink + remap-source 两个模块），
// 模块属于服务器而不是我们的连接——进程崩溃时不会自动消失。所以 Open 时会先清掉上次残留的同名模块，
// Close 时卸载本次加载的模块。

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

const (
	micSinkName   = "vox_mic_sink" // 虚拟麦克风背后的空设备：我们往里播放译音
	micSourceName = "vox_mic"      // 别的软件（Discord 等）选择的输入设备
	// 两个模块的参数里都含 micSinkName（remap 的 master 是它的 monitor），用它识别残留。
	moduleMarker = micSinkName
)

// System 是到音频服务器的一条连接，两条流水线共用。
type System struct {
	c   *pulse.Client
	pid string

	mu         sync.Mutex
	micModules []uint32 // 本进程加载的虚拟麦克风模块，Close 时卸载
}

// Open 连接音频服务器，并清理上次异常退出残留的虚拟麦克风。
func Open() (*System, error) {
	c, err := pulse.NewClient(pulse.ClientApplicationName("Vox"), pulse.ClientApplicationIconName("audio-input-microphone"))
	if err != nil {
		return nil, fmt.Errorf("audio: connect to sound server: %w", err)
	}
	s := &System{c: c, pid: strconv.Itoa(os.Getpid())}
	s.unloadStale()
	return s, nil
}

// Close 卸载本次创建的虚拟设备并断开连接。之后不能再使用 s。
func (s *System) Close() {
	s.mu.Lock()
	mods := s.micModules
	s.micModules = nil
	s.mu.Unlock()
	// 倒序卸载：先拆 remap-source（它依赖 null-sink 的 monitor），再拆 null-sink。
	for i := len(mods) - 1; i >= 0; i-- {
		_ = s.c.RawRequest(&proto.UnloadModule{ModuleIndex: mods[i]}, nil)
	}
	s.c.Close()
}

func (s *System) unloadStale() {
	var mods proto.GetModuleInfoListReply
	if err := s.c.RawRequest(&proto.GetModuleInfoList{}, &mods); err != nil {
		return
	}
	for i := len(mods) - 1; i >= 0; i-- {
		if strings.Contains(mods[i].ModuleArgs, moduleMarker) {
			_ = s.c.RawRequest(&proto.UnloadModule{ModuleIndex: mods[i].ModuleIndex}, nil)
		}
	}
}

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
	var srcs proto.GetSourceInfoListReply
	if err := s.c.RawRequest(&proto.GetSourceInfoList{}, &srcs); err != nil {
		return nil, fmt.Errorf("audio: list sources: %w", err)
	}
	var server proto.GetServerInfoReply
	_ = s.c.RawRequest(&proto.GetServerInfo{}, &server)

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

func (s *System) streams() ([]stream, error) {
	var sis proto.GetSinkInputInfoListReply
	if err := s.c.RawRequest(&proto.GetSinkInputInfoList{}, &sis); err != nil {
		return nil, fmt.Errorf("audio: list playback streams: %w", err)
	}
	var out []stream
	for _, si := range sis {
		p := si.Properties
		if prop(p, "application.process.id") == s.pid {
			continue // 我们自己的译音播放流，抓它会形成回环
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
	sts, err := s.streams()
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

// Capture 是一路正在进行的采集。
type Capture struct {
	s      *System
	rate   int
	onData func([]byte)

	mu  sync.Mutex
	rec *pulse.RecordStream
	cur uint32 // 跟随程序时，当前录的是哪一路 sink input

	stop chan struct{}
	done chan struct{}
}

// pcmWriter 把录音回调适配成 pulse.Writer。
type pcmWriter func([]byte)

func (w pcmWriter) Write(p []byte) (int, error) {
	// 回调跑在协议库的读循环里，p 可能被复用；拷贝一份再交出去。
	w(append([]byte(nil), p...))
	return len(p), nil
}
func (pcmWriter) Format() byte { return proto.FormatInt16LE }

func (c *Capture) open(opt pulse.RecordOption) error {
	// 选项顺序有讲究：Latency 依据前面设好的采样率和声道数换算字节数。
	// 20ms 一片，与内核按 20ms/帧设计的输入队列一致。
	rec, err := c.s.c.NewRecord(pcmWriter(c.onData), pulse.RecordMono, pulse.RecordSampleRate(c.rate),
		pulse.RecordLatency(0.02), pulse.RecordMediaName("Vox 采集"), opt)
	if err != nil {
		return err
	}
	rec.Start()
	c.rec = rec
	return nil
}

func (c *Capture) closeRec() {
	if c.rec != nil {
		c.rec.Close()
		c.rec = nil
	}
}

// Close 停止采集（幂等）。返回后不会再有 onData 回调。
func (c *Capture) Close() {
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	<-c.done
	c.mu.Lock()
	c.closeRec()
	c.mu.Unlock()
}

// CaptureDevice 从指定输入设备采集 rate Hz 单声道 PCM。onData 在音频线程里被调用，必须立即返回。
func (s *System) CaptureDevice(id string, rate int, onData func([]byte)) (*Capture, error) {
	c := &Capture{s: s, rate: rate, onData: onData, stop: make(chan struct{}), done: make(chan struct{})}
	close(c.done) // 设备采集没有后台跟随循环
	err := c.open(pulse.RecordRawOption(func(r *proto.CreateRecordStream) {
		r.SourceIndex = proto.Undefined
		r.SourceName = id
	}))
	if err != nil {
		return nil, fmt.Errorf("audio: capture %q: %w", id, err)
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
	c := &Capture{s: s, rate: rate, onData: onData, cur: proto.Undefined, stop: make(chan struct{}), done: make(chan struct{})}
	if err := c.follow(id); err != nil {
		return nil, err
	}
	if c.cur == proto.Undefined {
		return nil, fmt.Errorf("%w: %s", ErrNoProgram, id)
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
				_ = c.follow(id) // 列表偶尔失败就等下一轮
			}
		}
	}()
	return c, nil
}

// follow 选出该程序当前最合适的一路流（优先正在出声的、其次最新的），必要时切换录音目标。
func (c *Capture) follow(id string) error {
	sts, err := c.s.streams()
	if err != nil {
		return err
	}
	target := uint32(proto.Undefined)
	targetCorked := true
	for _, st := range sts {
		if st.program.ID != id {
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
	if target == c.cur {
		return nil
	}
	c.closeRec()
	c.cur = proto.Undefined
	if target == proto.Undefined {
		return nil
	}
	if err := c.open(pulse.RecordRawOption(func(r *proto.CreateRecordStream) { r.DirectOnInputIndex = target })); err != nil {
		return fmt.Errorf("audio: capture program %q: %w", id, err)
	}
	c.cur = target
	return nil
}

// Player 播放 rate Hz 单声道 PCM。
type Player struct {
	buf    *Buffer
	stream *pulse.PlaybackStream
}

// Write 送入待播放的 PCM（不阻塞）。
func (p *Player) Write(pcm []byte) { p.buf.Write(pcm) }

// Clear 丢掉还没播出去的部分。
func (p *Player) Clear() { p.buf.Clear() }

// Close 停止播放。
func (p *Player) Close() { p.stream.Close() }

// Play 打开一路播放流。sink 为空表示系统默认输出设备（会跟随用户在系统里切换耳机）。
func (s *System) Play(sink string, rate int, name string) (*Player, error) {
	// 上限 60 秒：正常情况下译音几乎是边到边播，这只是防止异常时内存和延迟无限增长。
	p := &Player{buf: NewBuffer(rate * 2 * 60)}
	opts := []pulse.PlaybackOption{pulse.PlaybackMono, pulse.PlaybackSampleRate(rate), pulse.PlaybackLatency(0.1), pulse.PlaybackMediaName(name)}
	if sink != "" {
		dev, err := s.c.SinkByID(sink)
		if err != nil {
			return nil, fmt.Errorf("audio: output device %q: %w", sink, err)
		}
		opts = append(opts, pulse.PlaybackSink(dev))
	}
	st, err := s.c.NewPlayback(pulse.NewReader(p.buf, proto.FormatInt16LE), opts...)
	if err != nil {
		return nil, fmt.Errorf("audio: open playback: %w", err)
	}
	st.Start()
	p.stream = st
	return p, nil
}

// VirtualMic 确保虚拟麦克风存在，返回应该往里播放的设备名（传给 Play）。
// 虚拟麦克风一旦建好就保留到 Close，这样用户在 Discord 里选好它之后，停止/重开翻译不会让设备消失。
func (s *System) VirtualMic() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.micModules) > 0 {
		return micSinkName, nil
	}
	// 嵌套引号：外层单引号是模块参数的值，里面是一条 proplist，description 带空格所以再套双引号。
	sinkArgs := fmt.Sprintf(`sink_name=%s channels=1 channel_map=mono sink_properties='device.description="%s"'`,
		micSinkName, "Vox 内部（无需选择）")
	srcArgs := fmt.Sprintf(`source_name=%s master=%s.monitor channels=1 channel_map=mono source_properties='device.description="%s"'`,
		micSourceName, micSinkName, "Vox 虚拟麦克风")
	for _, m := range []proto.LoadModule{{Name: "module-null-sink", Args: sinkArgs}, {Name: "module-remap-source", Args: srcArgs}} {
		var r proto.LoadModuleReply
		if err := s.c.RawRequest(&m, &r); err != nil {
			for i := len(s.micModules) - 1; i >= 0; i-- {
				_ = s.c.RawRequest(&proto.UnloadModule{ModuleIndex: s.micModules[i]}, nil)
			}
			s.micModules = nil
			return "", fmt.Errorf("audio: create virtual microphone (%s): %w", m.Name, err)
		}
		s.micModules = append(s.micModules, r.ModuleIndex)
	}
	return micSinkName, nil
}
