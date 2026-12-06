// Package pipeline 把"采集 → 内核会话 → 播放 + 字幕"串成一条实时翻译流水线。
//
// 两种流水线结构相同，只是两端不同：
//
//	Listen（听进来）  某个程序的声音 → 翻译 → 默认输出设备（耳机）
//	Speak （说出去）  麦克风         → 翻译 → 虚拟麦克风（供 Discord 等选作输入）
//
// 内核以 Go 库的形式进程内嵌入：这里直接调 engine.Tenant.Open，帧在 channel 里流动，不经过任何网络入口。
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"
)

// Kind 区分两条流水线。
type Kind string

const (
	Listen Kind = "listen"
	Speak  Kind = "speak"
	// Remote 不是本机的流水线：别的机器推给本机的字（本机是收字方 B），字幕带 From / Peer。
	Remote Kind = "remote"
)

// Config 是一条流水线的设置。
type Config struct {
	Kind    Kind   `json:"kind"`
	Program string `json:"program"` // Listen：要抓的程序 ID（audio.Program.ID）
	Mic     string `json:"mic"`     // Speak：麦克风设备 ID，空 = 系统默认输入
	Source  string `json:"source"`  // 源语种代码，空或 "auto" = 自动识别
	Target  string `json:"target"`  // 目标语种代码
	// Model 是用哪个模型（Models 里的 Name），空 = 按语种自动选（见 Pick）。
	Model string `json:"model"`
	// Output 是 Listen 的译音输出设备，空 = 系统默认输出。界面不暴露，留给命令行工具把声音导到临时设备。
	// Speak 总是输出到虚拟麦克风。
	Output string `json:"-"`
	// Deliver 是 Speak 的字还要送到的机器（「经别的电脑」里勾了「把我说的话送过去」的）。由谁调模型、
	// 怎么送到由内核按整段延迟定（engine.OpenOptions.Deliver），App 只管列出来。
	Deliver []contract.Receiver `json:"-"`
}

// 状态值。
const (
	StateConnecting   = "connecting"
	StateRunning      = "running"
	StateReconnecting = "reconnecting"
	StateStopped      = "stopped"
	StateError        = "error"
)

// Status 是流水线状态变化。
type Status struct {
	Kind   Kind   `json:"kind"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	// Route 是这条流水线由哪台机器、经哪条路调哪个模型；选定模型后就有。
	Route *Route `json:"route,omitempty"`
	// Deliver 是 Speak 的字送到的每台机器各自送到没有（不论由谁调模型，结果都报回本机）；没有收字方时为空。
	Deliver []Delivery `json:"deliver,omitempty"`
}

// Delivery 是一台收字方的送字情况。
type Delivery struct {
	Node  string                 `json:"node"`
	Name  string                 `json:"name"` // 名单里起的名字，没起过时是身份前几位
	State contract.DeliveryState `json:"state"`
	Error string                 `json:"error,omitempty"`
}

// Route 告诉用户模型是谁在调，来自内核会话信息（engine.SessionInfo 的 Node / Security）。
type Route struct {
	Machine string `json:"machine"` // 调模型的机器："本机"，或名单里给对方起的名字；没起过名字时为空，界面显示 Node 的前几位
	Node    string `json:"node,omitempty"`
	// Security 是整条路线的安全等级（direct / own / other / unknown），Path 是它给人看的说法。
	Security contract.Security `json:"security"`
	Path     string            `json:"path"`
	Vendor   string            `json:"vendor"` // 厂商显示名
	Model    string            `json:"model"`  // 模型显示名
}

// routeOf 把内核的会话信息翻成给人看的路线。m 是选中的模型，提供厂商和模型的显示名。
// name 把机器身份换成用户在名单里起的名字（可为 nil；返回空 = 没起过名字，界面显示身份的前几位）。
func routeOf(info engine.SessionInfo, m Model, name func(string) string) *Route {
	r := &Route{Machine: "本机", Node: info.Node, Security: info.Security, Vendor: m.VendorName, Model: m.Title}
	if info.Node != "" {
		r.Machine = ""
		if name != nil {
			r.Machine = name(info.Node)
		}
	}
	switch info.Security {
	case contract.SecurityDirect:
		r.Path = "直连"
	case contract.SecurityOwn:
		r.Path = "经自己的机器"
	case contract.SecurityOther:
		r.Path = "经别人的节点（对方能看到内容）"
	default:
		r.Path = "路线未知"
	}
	return r
}

// Caption 是带流水线归属的一条字幕快照。
type Caption struct {
	Kind Kind `json:"kind"`
	contract.Caption
	// From / Peer 只在 Remote 时有：说话的人（名单里给那台机器起的名字）和那台机器的身份。
	From string `json:"from,omitempty"`
	Peer string `json:"peer,omitempty"`
}

// Callbacks 接收流水线的输出。会在流水线自己的 goroutine 里被调用，实现应尽快返回。
type Callbacks struct {
	Status  func(Status)
	Caption func(Caption)
	// MachineName 把机器身份换成名单里起的名字，用来显示是哪台机器调的模型；可为 nil。
	MachineName func(id string) string
}

// Pipeline 是一条运行中的流水线。
type Pipeline struct {
	cfg   Config
	t     *engine.Tenant
	cb    Callbacks
	model Model
	route *Route // 当前会话的路线，只在 run 的 goroutine 里读写；每次（重）连后按内核的会话信息更新

	// 送字：mu 管 sess（当前会话，SetDeliver 要在它上面改）和 cfg.Deliver（重连时用当前这组）。
	mu   sync.Mutex
	sess *engine.Session
	dver int // cfg.Deliver 改过几次：开会话期间改了，开好后补交给会话
	// 送字情况、最近一次状态，只在 run 的 goroutine 里读写：收到送字情况时带着最近的状态重发一次。
	deliv      map[string]contract.Delivery
	lastState  string
	lastDetail string

	capture *audio.Capture
	player  *audio.Player
	frames  chan []byte // 采集回调 → 主循环，20ms 左右一片 PCM
	inRate  int

	cancel context.CancelFunc
	done   chan struct{}

	// 音频侧健康状态（只在 run 所在的 goroutine 里读写）。
	audioKick     chan struct{} // 采集/播放的健康状态变了
	audioErr      error         // 非 nil = 音频服务断开，正在等它恢复
	audioDeadline <-chan time.Time
}

// audioGiveUp：音频服务断开这么久还没恢复就停止流水线并报错，而不是一直空跑（空跑也在消耗模型额度）。
var audioGiveUp = 30 * time.Second

// Start 打开采集与播放、启动会话循环。采集或播放打不开（比如程序没在出声）会直接返回错误。
func Start(sys *audio.System, t *engine.Tenant, cfg Config, cb Callbacks) (*Pipeline, error) {
	if cfg.Target == "" {
		return nil, errors.New("pipeline: target language is required")
	}
	if cfg.Source == "auto" {
		cfg.Source = ""
	}
	m, err := Pick(Models(t), cfg.Model, cfg.Source, cfg.Target, LanguageName)
	if err != nil {
		return nil, err
	}
	profile := m.Name
	spec, err := specOf(t, profile)
	if err != nil {
		return nil, err
	}

	p := &Pipeline{cfg: cfg, t: t, cb: cb, model: m, frames: make(chan []byte, 64), inRate: spec.AudioIn.Rate,
		done: make(chan struct{}), audioKick: make(chan struct{}, 1)}

	out := cfg.Output
	name := "Vox 译音"
	if cfg.Kind == Speak {
		if out, err = sys.VirtualMic(); err != nil {
			return nil, err
		}
		name = "Vox 译音 → 虚拟麦克风"
	}
	if p.player, err = sys.Play(out, spec.AudioOut.Rate, name); err != nil {
		return nil, err
	}

	// 采集回调跑在音频库的读循环里，绝不能阻塞：满了就丢这一片（主循环卡住时宁可丢音也不能拖死音频连接）。
	onData := func(pcm []byte) {
		select {
		case p.frames <- pcm:
		default:
		}
	}
	switch cfg.Kind {
	case Listen:
		p.capture, err = sys.CaptureProgram(cfg.Program, p.inRate, onData)
	case Speak:
		p.capture, err = sys.CaptureDevice(cfg.Mic, p.inRate, onData)
	default:
		err = fmt.Errorf("pipeline: unknown kind %q", cfg.Kind)
	}
	if err != nil {
		p.player.Close()
		return nil, err
	}
	// 音频服务器重启时采集和播放会中断、由 audio 层自动恢复；这里只负责把状态告诉用户、等太久就放弃。
	p.capture.OnHealth(p.kickAudio)
	p.player.OnHealth(p.kickAudio)

	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	go p.run(ctx, profile)
	return p, nil
}

func specOf(t *engine.Tenant, profile string) (contract.Spec, error) {
	for _, pi := range t.Profiles() {
		if pi.Name == profile {
			if pi.Spec == nil || pi.Spec.AudioIn == nil || pi.Spec.AudioOut == nil ||
				pi.Spec.AudioIn.Codec != contract.CodecPCM16 || pi.Spec.AudioOut.Codec != contract.CodecPCM16 {
				return contract.Spec{}, fmt.Errorf("pipeline: profile %q does not declare pcm16 audio in/out", profile)
			}
			return *pi.Spec, nil
		}
	}
	return contract.Spec{}, fmt.Errorf("pipeline: profile %q not configured", profile)
}

// Stop 停止流水线并等它收尾（幂等）。
func (p *Pipeline) Stop() {
	p.cancel()
	<-p.done
}

func (p *Pipeline) kickAudio() {
	select {
	case p.audioKick <- struct{}{}:
	default:
	}
}

// checkAudio 读出采集/播放的健康状态，在 正常 ⇄ 中断 之间切换时更新界面。ready 表示当前会话已就绪。
func (p *Pipeline) checkAudio(ready bool) {
	err := p.player.Health()
	if err == nil {
		err = p.capture.Health()
	}
	switch {
	case err != nil && p.audioErr == nil:
		p.audioErr = err
		p.audioDeadline = time.After(audioGiveUp)
		p.status(StateReconnecting, audioDetail(err))
	case err == nil && p.audioErr != nil:
		p.audioErr, p.audioDeadline = nil, nil
		if ready {
			p.status(StateRunning, "")
		}
	}
}

func audioDetail(err error) string { return "音频服务中断，正在恢复：" + err.Error() }

// errAudioLost：音频服务断开超过 audioGiveUp 仍未恢复。
func (p *Pipeline) errAudioLost() error {
	return fmt.Errorf("音频服务中断超过 %d 秒仍未恢复，翻译已停止：%w", int(audioGiveUp/time.Second), p.audioErr)
}

// Done 在流水线结束（被 Stop 或出错退出）后关闭。
func (p *Pipeline) Done() <-chan struct{} { return p.done }

func (p *Pipeline) status(state string, detail string) {
	p.lastState, p.lastDetail = state, detail
	if p.cb.Status != nil {
		p.cb.Status(Status{Kind: p.cfg.Kind, State: state, Detail: detail, Route: p.route, Deliver: p.deliveries()})
	}
}

// deliveries 按当前这组收字方的顺序列出各自的情况（中途去掉的不再显示）。
func (p *Pipeline) deliveries() []Delivery {
	p.mu.Lock()
	recv := p.cfg.Deliver
	p.mu.Unlock()
	var out []Delivery
	for _, r := range recv {
		id := r.Node()
		d, ok := p.deliv[id]
		if !ok {
			d = contract.Delivery{Node: id, State: contract.DeliveryConnecting}
		}
		n := ""
		if p.cb.MachineName != nil {
			n = p.cb.MachineName(id)
		}
		if n == "" {
			n = id[:min(len(id), 8)]
		}
		out = append(out, Delivery{Node: id, Name: n, State: d.State, Error: d.Error})
	}
	return out
}

// SetDeliver 说话中途换字送到的机器，立即生效（由谁调模型不变；内核把新的一组交给正在调的那台）。
// 正在重连时只记下，下一个会话用新的一组。对方是不支持中途换的老版本时返回错误，新加的那台报「没送到」。
func (p *Pipeline) SetDeliver(recv []contract.Receiver) error {
	p.mu.Lock()
	p.cfg.Deliver = append([]contract.Receiver(nil), recv...)
	p.dver++
	sess := p.sess
	p.mu.Unlock()
	if sess == nil {
		return nil
	}
	if err := sess.SetDeliver(recv); err != nil && !errors.Is(err, engine.ErrSessionEnded) {
		return err
	}
	return nil
}

// 重连策略：
//   - 第一次连接就失败（密钥错、额度用尽、不支持的参数……）直接报错退出，让用户立刻看到原因；
//   - 跑起来之后断开（服务端在长时间无语义结果后会主动断开，网络也可能抖）就自动重连，
//     连续失败时指数退避；连续 maxRetries 次连不上才放弃。百炼按每分钟建连次数限流，退避不能省。
const (
	maxRetries  = 5
	baseBackoff = 2 * time.Second
	// 会话至少活过这么久，才算"跑起来过"，下次断开时重置退避。
	stableAfter = 10 * time.Second
)

func (p *Pipeline) run(ctx context.Context, profile string) {
	defer func() {
		// 不论是被 Stop 还是自己出错退出，都在这里放掉音频资源：先停采集，再关播放。
		p.capture.Close()
		p.player.Close()
		close(p.done)
	}()
	params, _ := json.Marshal(map[string]string{"target_language": p.cfg.Target, "source_language": p.cfg.Source})

	everReady := false
	failures := 0
	for {
		if everReady {
			p.status(StateReconnecting, "")
		} else {
			p.status(StateConnecting, "")
		}
		started := time.Now()
		ready, err := p.session(ctx, profile, params)
		if ctx.Err() != nil {
			p.status(StateStopped, "")
			return
		}
		if errors.Is(err, errAudioGaveUp) {
			p.status(StateError, p.errAudioLost().Error())
			return
		}
		everReady = everReady || ready
		if !everReady {
			p.status(StateError, errText(err))
			return
		}
		if time.Since(started) >= stableAfter {
			failures = 0
		}
		failures++
		if failures > maxRetries {
			p.status(StateError, errText(err))
			return
		}
		backoff := baseBackoff << (failures - 1)
		if failures == 1 {
			backoff = 0 // 正常跑过一段后断开，立即重连，尽量少丢话
		}
		p.status(StateReconnecting, errText(err))
		wait := time.After(backoff)
	backoffWait:
		for {
			select {
			case <-ctx.Done():
				p.status(StateStopped, "")
				return
			case <-p.audioKick:
				p.checkAudio(false)
			case <-p.audioDeadline:
				p.status(StateError, p.errAudioLost().Error())
				return
			case <-wait:
				break backoffWait
			}
		}
	}
}

var errAudioGaveUp = errors.New("pipeline: audio did not recover")

func errText(err error) string {
	if err == nil {
		return "会话被服务端结束"
	}
	return err.Error()
}

// session 跑一个内核会话直到它结束；返回期间是否进入过就绪状态，以及结束原因。
func (p *Pipeline) session(ctx context.Context, profile string, params json.RawMessage) (ready bool, err error) {
	p.mu.Lock()
	recv, ver := p.cfg.Deliver, p.dver
	p.mu.Unlock()
	sess, err := p.t.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Params: params, Deliver: recv})
	if err != nil {
		return false, err
	}
	// 开会话（选路要量延迟）期间用户改了送到哪些机器：开好后把新的一组补交给会话。
	p.mu.Lock()
	p.sess = sess
	if p.dver != ver {
		recv = p.cfg.Deliver
	} else {
		recv = nil
	}
	changed := p.dver != ver
	p.mu.Unlock()
	if changed {
		_ = sess.SetDeliver(recv)
	}
	p.deliv = map[string]contract.Delivery{}
	defer func() {
		p.mu.Lock()
		p.sess = nil
		p.mu.Unlock()
		sess.Cancel()
	}()
	p.route = routeOf(sess.Info(), p.model, p.cb.MachineName) // 重连可能换路线（内核按延迟和安全等级重新选），每次都更新
	// 先订阅再 Start，保证不漏掉第一帧。音频按 Realtime（跟不上就丢旧的），字幕/控制按 Reliable。
	audioSub := sess.Subscribe(queue.Realtime, 256, contract.KindAudio)
	textSub := sess.Subscribe(queue.Reliable, 1024, contract.KindText, contract.KindControl)
	defer audioSub.Close()
	defer textSub.Close()
	sess.Start()

	// 程序暂停时采集没有数据。补静音保持音频流连续：一是让上游的断句（VAD）看到"话说完了"
	// 从而尽快出最后一句译文，二是避免连接因长时间没有输入被当成空闲。
	silence := make([]byte, p.inRate*2/50) // 20ms
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	lastAudio := time.Now()

	audioC := audioSub.C()
	p.checkAudio(ready) // 上一个会话期间可能有没处理的状态变化
	for {
		select {
		case <-ctx.Done():
			return ready, ctx.Err()

		case <-p.audioKick:
			p.checkAudio(ready)

		case <-p.audioDeadline:
			return ready, errAudioGaveUp

		case pcm := <-p.frames:
			lastAudio = time.Now()
			_ = sess.Send(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})

		case <-tick.C:
			if time.Since(lastAudio) > 200*time.Millisecond {
				_ = sess.Send(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: silence})
			}

		case f, ok := <-audioC:
			if !ok {
				audioC = nil // 会话结束时两路订阅都会关闭，以文本那路为准
				continue
			}
			p.player.Write(f.Data)

		case f, ok := <-textSub.C():
			if !ok {
				<-sess.Done()
				return ready, sess.Err()
			}
			switch {
			case f.IsControl(contract.CtlReady):
				ready = true
				if p.audioErr != nil {
					p.status(StateReconnecting, audioDetail(p.audioErr))
				} else {
					p.status(StateRunning, "")
				}
			case f.IsControl(contract.CtlDeliver):
				if d, ok := contract.ParseDelivery(f); ok && p.deliv[d.Node] != d {
					p.deliv[d.Node] = d
					p.status(p.lastState, p.lastDetail)
				}
			case f.Kind == contract.KindText && f.Codec == contract.CodecCaption && p.cb.Caption != nil:
				var c contract.Caption
				if json.Unmarshal(f.Data, &c) == nil {
					p.cb.Caption(Caption{Kind: p.cfg.Kind, Caption: c})
				}
			}
		}
	}
}
