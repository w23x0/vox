package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/plugin"
)

// 只有 host 为流和订阅建立联系。进程之间不共享管道、设置或其他插件的标识。
type pluginHost struct {
	mu                    sync.Mutex
	root                  string
	ctx                   context.Context
	cancel                context.CancelFunc
	closed, paused        bool
	personalLanguage      string
	screen                screenConfig
	epoch, next, revision uint64
	problem               string
	plugins               map[string]*installed
	streams               map[uint64]*liveStream
	changed               chan struct{}
	notify                func(string, any)
	workers               sync.WaitGroup
	core                  *Core
	hotkeySubs            map[string]hotkeySub // 内部动作 ID -> 订阅它的进程
	githubAPI             string
	httpClient            *http.Client
}

type hotkeySub struct {
	proc   *process
	action string // 插件侧的动作名
}

type installed struct {
	manifest plugin.Manifest
	config   pluginConfig
	problem  string
	run      *process
	kept     keptRoutes // 改选项重启前用户选的来源
}
type process struct {
	p          *installed
	ctx        context.Context
	cancel     context.CancelFunc
	out        chan delivery
	queued     int
	ready      bool
	status     string
	instance   uint64
	views      map[string]*viewRun
	inputs     map[string]*liveStream
	requests   map[string]*subscription
	lastStream uint64

	micMu      sync.Mutex
	micStop    func() error
	micDone    chan struct{} // 录音已停，转发协程送完剩下的就退出
	micDrained chan struct{} // 转发协程已退出

	models map[string]*modelCall // 进行中的模型调用，由 h.mu 保护
}
type delivery struct {
	msg plugin.Message
	// 涉及正文时在真正写入前复查，防止停用、切源、暂停后队列里的旧内容继续发。
	sub                     *subscription
	stream, epoch, revision uint64
	sent                    chan struct{} // 非空时，处理完这一条就关闭
}

func newPluginHost(ctx context.Context, dir string, notify func(string, any)) *pluginHost {
	ctx, cancel := context.WithCancel(ctx)
	h := &pluginHost{root: dir, ctx: ctx, cancel: cancel, notify: notify, plugins: map[string]*installed{}, streams: map[uint64]*liveStream{}, hotkeySubs: map[string]hotkeySub{}, changed: make(chan struct{}, 1)}
	h.load()
	return h
}
func (h *pluginHost) signal() {
	h.revision++
	select {
	case h.changed <- struct{}{}:
	default:
	}
}
func (h *pluginHost) start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.workers.Go(func() {
		for {
			select {
			case <-h.ctx.Done():
				return
			case <-h.changed:
				// 合并同一批字幕和状态变化。没有新数据时不唤醒桌面。
				select {
				case <-h.ctx.Done():
					return
				case <-time.After(24 * time.Millisecond):
				}
				h.notify("workspace", h.snapshot())
			}
		}
	})
	for _, p := range h.plugins {
		if p.config.Enabled {
			_ = h.startLocked(p)
		}
	}
}
func (h *pluginHost) close() {
	h.mu.Lock()
	h.closed = true
	h.cancel()
	for _, p := range h.plugins {
		h.stopLocked(p)
	}
	for _, s := range h.streams {
		h.closeStream(s)
	}
	h.mu.Unlock()
	h.workers.Wait()
}

func (h *pluginHost) stopLocked(p *installed) {
	r := p.run
	if r == nil {
		return
	}
	p.run = nil
	hadHotkey := false
	for internal, sub := range h.hotkeySubs {
		if sub.proc == r {
			delete(h.hotkeySubs, internal)
			hadHotkey = true
		}
	}
	if hadHotkey && h.core != nil {
		h.core.hk.removeOwner(p.manifest.ID)
	}
	r.cancel()
	for _, sub := range r.requests {
		h.unbind(r, sub)
	}
	for _, s := range r.inputs {
		h.closeStream(s)
	}
	_, _ = h.stopMicrophone(r)
}
func (h *pluginHost) failed(r *process, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.p.run == r {
		h.stopLocked(r.p)
		r.p.problem = reason
		h.signal()
	}
}

func pluginEnv() []string {
	// 不继承宿主的密钥、调试开关和其他应用变量。进程仍以当前用户身份运行。
	env := []string{}
	for _, k := range []string{"HOME", "PATH", "LANG", "LC_ALL", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY", "XAUTHORITY", "PULSE_SERVER", "SystemRoot", "TEMP", "TMP"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (h *pluginHost) startLocked(p *installed) error {
	dir := h.dir(p.manifest.ID)
	assets, err := readAssets(dir, p.manifest)
	if err != nil {
		p.problem = err.Error()
		h.signal()
		return err
	}
	ctx, cancel := context.WithCancel(h.ctx)
	r := &process{p: p, instance: h.number(), ctx: ctx, cancel: cancel, inputs: map[string]*liveStream{}, requests: map[string]*subscription{}}
	r.initViews(assets)
	if p.manifest.Entry == "" {
		p.run = r
		r.ready = true
		p.problem = ""
		h.signal()
		return nil
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, p.manifest.Entry))
	cmd.Dir = dir
	cmd.Env = append(pluginEnv(), "VOX_CONFIG_DIR="+h.root)
	cmd.WaitDelay = time.Second
	configurePluginProcess(cmd)
	fail := func() error {
		cancel()
		p.problem = "无法启动插件，请检查程序和运行环境"
		h.signal()
		return errors.New(p.problem)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return fail()
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return fail()
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		in.Close()
		return fail()
	}
	if err = cmd.Start(); err != nil {
		return fail()
	}
	last := lastLine(stderr)
	r.out = make(chan delivery, 128)
	p.run = r
	p.problem = ""
	h.queue(r, delivery{msg: plugin.Message{Op: "start", Settings: p.config.Values, Language: h.personalLanguage, Paused: h.paused}})
	h.workers.Go(func() { h.write(r, in) })
	h.workers.Go(func() {
		timer := time.AfterFunc(8*time.Second, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if r.p.run == r && !r.ready {
				h.stopLocked(p)
				p.problem = "插件没有在 8 秒内就绪"
				h.signal()
			}
		})
		defer timer.Stop()
		// 后代进程即使继承了 stdout，停用时也不会把宿主卡在 Scan。
		defer context.AfterFunc(ctx, func() { out.Close(); in.Close() })()
		reader := bufio.NewScanner(out)
		reader.Buffer(nil, plugin.MaxLine)
		reason := ""
		for reader.Scan() {
			var msg plugin.Message
			if plugin.Decode(reader.Bytes(), &msg) != nil {
				reason = "插件发来了无法识别的消息"
				break
			}
			h.mu.Lock()
			if p.run != r || ctx.Err() != nil {
				h.mu.Unlock()
				break
			}
			err := h.receive(r, msg)
			h.mu.Unlock()
			if err != nil {
				reason = err.Error()
				break
			}
		}
		if reader.Err() != nil {
			reason = "插件输出中断或单条消息过大"
		}
		if reason == "" {
			reason = "插件自己退出了"
			// 插件退出前写到 stderr 的最后一行通常就是原因。
			select {
			case line := <-last:
				if line != "" {
					reason += "：" + line
				}
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		h.failed(r, reason)
		_ = cmd.Wait()
	})
	h.signal()
	return nil
}

// lastLine 读完 r，给出最后一行有内容的文字。一直读是为了不让写得多的插件卡住。
func lastLine(r io.Reader) <-chan string {
	out := make(chan string, 1)
	go func() {
		var last string
		buf := bufio.NewReaderSize(r, 4096)
		for {
			line, _, err := buf.ReadLine() // 太长的行会分几段给出，留最后一段就够
			if s := strings.TrimSpace(string(line)); s != "" {
				last = s
			}
			if err != nil {
				break
			}
		}
		if n := []rune(strings.ToValidUTF8(last, "")); len(n) > 300 {
			last = string(n[:300]) + "…"
		}
		if !plugin.Label(last, 4096) {
			last = ""
		}
		out <- last
	}()
	return out
}

// 不在宿主锁内等待管道。卡死的接收程序只影响自己的订阅。
func (h *pluginHost) queue(r *process, d delivery) {
	if r.ctx.Err() != nil {
		return
	}
	size := len(d.msg.Value)
	if r.queued+size <= 8<<20 {
		select {
		case r.out <- d:
			r.queued += size
			return
		default:
		}
	}
	r.cancel()
	r.p.problem = "插件来不及处理信息，已断开"
}
func (h *pluginHost) write(r *process, w io.WriteCloser) {
	defer w.Close()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for {
		select {
		case <-r.ctx.Done():
			return
		case d := <-r.out:
			h.mu.Lock()
			r.queued -= len(d.msg.Value)
			allowed := r.p.run == r && r.ctx.Err() == nil
			if s := d.sub; s != nil {
				allowed = allowed && r.requests[s.port.ID] == s && s.revision == d.revision && s.stream == d.stream
				if d.msg.Op == "deliver" {
					allowed = allowed && (s.port.Scope == plugin.Local || !h.paused && h.epoch == d.epoch)
				}
			}
			h.mu.Unlock()
			if allowed && enc.Encode(d.msg) != nil {
				h.failed(r, "插件连接已关闭")
				return
			}
			if d.sent != nil {
				close(d.sent)
			}
		}
	}
}
