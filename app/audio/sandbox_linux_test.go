package audio

// 这些测试连真实的音频服务器，所以只在私有沙盒里跑：VOX_AUDIO_SANDBOX 指向沙盒目录，
// PULSE_SERVER 必须在它里面，否则跳过——绝不在用户正在用的 PipeWire/PulseAudio 上建删设备或重启服务。
// VOX_AUDIO_SANDBOX_CTL 是控制沙盒的脚本：<脚本> <沙盒目录> up|down|restart。
//
// 两个"实例"用子进程模拟（重新执行测试二进制，VOX_AUDIO_HELPER 指定角色）：
//   mic   建好虚拟麦克风后挂着不动（被 SIGKILL 时就是"崩溃残留"）
//   tone  往默认输出设备持续播 440Hz 正弦，充当"正在发声的程序"；它用的也是 System，服务器重启后自己会恢复

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

func TestMain(m *testing.M) {
	switch os.Getenv("VOX_AUDIO_HELPER") {
	case "mic":
		s, err := Open()
		if err == nil {
			_, err = s.VirtualMic()
		}
		helperReady(err)
		select {}
	case "tone":
		s, err := Open()
		var p *Player
		if err == nil {
			p, err = s.Play("", 16000, "voxtest tone")
		}
		helperReady(err)
		playTone(p.Write, make(chan struct{}))
	}
	os.Exit(m.Run())
}

func helperReady(err error) {
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	fmt.Println("READY")
}

// playTone 每 20ms 写 20ms 的 16kHz 440Hz 正弦，直到 stop 关闭。
func playTone(write func([]byte), stop <-chan struct{}) {
	const rate = 16000
	n := 0
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		buf := make([]byte, rate/50*2)
		for i := 0; i < len(buf); i += 2 {
			v := int16(10000 * math.Sin(2*math.Pi*440*float64(n)/rate))
			buf[i], buf[i+1] = byte(v), byte(v>>8)
			n++
		}
		write(buf)
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

func peak(pcm []byte) int {
	m := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8))
		if v < 0 {
			v = -v
		}
		m = max(m, v)
	}
	return m
}

// loudCounter 统计"有声音"的数据片数。
type loudCounter struct{ n atomic.Int64 }

func (l *loudCounter) onData(p []byte) {
	if peak(p) > 3000 {
		l.n.Add(1)
	}
}

type sandboxEnv struct {
	t   *testing.T
	dir string
	ctl string
}

func sandbox(t *testing.T) *sandboxEnv {
	t.Helper()
	dir := os.Getenv("VOX_AUDIO_SANDBOX")
	if dir == "" {
		t.Skip("需要私有 PipeWire 沙盒：设置 VOX_AUDIO_SANDBOX（绝不对真实音频服务器运行）")
	}
	if !strings.HasPrefix(os.Getenv("PULSE_SERVER"), "unix:"+dir) {
		t.Fatalf("PULSE_SERVER=%q 不在沙盒 %q 里，拒绝运行", os.Getenv("PULSE_SERVER"), dir)
	}
	return &sandboxEnv{t: t, dir: dir, ctl: os.Getenv("VOX_AUDIO_SANDBOX_CTL")}
}

func (e *sandboxEnv) run(arg string) {
	e.t.Helper()
	if e.ctl == "" {
		e.t.Fatal("需要 VOX_AUDIO_SANDBOX_CTL")
	}
	if out, err := exec.Command(e.ctl, e.dir, arg).CombinedOutput(); err != nil {
		e.t.Fatalf("sandbox %s: %v\n%s", arg, err, out)
	}
}

// helper 启动一个子进程实例并等它就绪。
func helper(t *testing.T, role string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "VOX_AUDIO_HELPER="+role)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, _ := bufio.NewReader(out).ReadString('\n')
	if strings.TrimSpace(line) != "READY" {
		t.Fatalf("helper %s: %q", role, line)
	}
	return cmd
}

// inspect 用一条独立连接看服务器上的实际情况。
func inspect(t *testing.T, f func(c *pulse.Client)) {
	t.Helper()
	c, err := pulse.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f(c)
}

func hasSource(t *testing.T, name string) bool {
	t.Helper()
	found := false
	inspect(t, func(c *pulse.Client) {
		var srcs proto.GetSourceInfoListReply
		if err := c.RawRequest(&proto.GetSourceInfoList{}, &srcs); err != nil {
			t.Fatal(err)
		}
		for _, s := range srcs {
			found = found || s.SourceName == name
		}
	})
	return found
}

// micOwners 返回服务器上所有虚拟麦克风模块的主人标识（无标识的记为 "-"）。
func micOwners(t *testing.T) []string {
	t.Helper()
	var out []string
	inspect(t, func(c *pulse.Client) {
		var mods proto.GetModuleInfoListReply
		if err := c.RawRequest(&proto.GetModuleInfoList{}, &mods); err != nil {
			t.Fatal(err)
		}
		for _, m := range mods {
			if strings.Contains(m.ModuleArgs, moduleMarker) {
				o := moduleOwner(m.ModuleArgs)
				if o == "" {
					o = "-"
				}
				out = append(out, o)
			}
		}
	})
	return out
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("等待超时（%v）：%s", d, what)
}

func mustOpen(t *testing.T) *System {
	t.Helper()
	s, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 两个实例同时在线：后开的不能清掉先开的虚拟麦克风，自己要建时明确报 ErrMicInUse；
// 先开的退出后，残留被正确收走。
func TestSandboxTwoInstances(t *testing.T) {
	sandbox(t)
	a := mustOpen(t)
	if _, err := a.VirtualMic(); err != nil {
		t.Fatal(err)
	}
	if got := micOwners(t); len(got) != 2 || got[0] != a.owner || got[1] != a.owner {
		t.Fatalf("A 的虚拟麦克风模块应带 A 的标识，实际 %v", got)
	}

	b := mustOpen(t) // Open 会清扫残留
	if !hasSource(t, micSourceName) {
		t.Fatal("第二个实例启动时清掉了第一个实例的虚拟麦克风")
	}
	if _, err := b.VirtualMic(); !errors.Is(err, ErrMicInUse) {
		t.Fatalf("第二个实例建虚拟麦克风应报 ErrMicInUse，实际 %v", err)
	}
	b.Close()
	if !hasSource(t, micSourceName) {
		t.Fatal("第二个实例退出时清掉了第一个实例的虚拟麦克风")
	}
	a.Close()
	waitFor(t, 2*time.Second, "A 退出后虚拟麦克风被卸载", func() bool { return !hasSource(t, micSourceName) })
}

// 跨进程：另一个进程的实例在线时不动它；它崩溃（SIGKILL，来不及卸载）后，残留会被清掉、由本实例重建。
// 旧版本留下的无标识模块也当残留处理。
func TestSandboxCrossProcessAndStale(t *testing.T) {
	sandbox(t)
	h := helper(t, "mic")
	s := mustOpen(t)
	defer s.Close()
	if !hasSource(t, micSourceName) {
		t.Fatal("本实例启动时清掉了另一个在线进程的虚拟麦克风")
	}
	if _, err := s.VirtualMic(); !errors.Is(err, ErrMicInUse) {
		t.Fatalf("另一个进程在用时应报 ErrMicInUse，实际 %v", err)
	}

	_ = h.Process.Kill() // 模拟崩溃：模块还留在服务器上
	_ = h.Wait()
	time.Sleep(200 * time.Millisecond)
	if !hasSource(t, micSourceName) {
		t.Fatal("预期崩溃后虚拟麦克风残留（这一步验证测试本身）")
	}
	if _, err := s.VirtualMic(); err != nil {
		t.Fatalf("主人已不在线，应清掉残留并重建：%v", err)
	}
	if got := micOwners(t); len(got) != 2 || got[0] != s.owner || got[1] != s.owner {
		t.Fatalf("重建后应只剩本实例的两个模块，实际 %v", got)
	}
	s.Close()

	// 旧版本残留：没有 vox.owner 标识
	inspect(t, func(c *pulse.Client) {
		var r proto.LoadModuleReply
		if err := c.RawRequest(&proto.LoadModule{Name: "module-null-sink", Args: "sink_name=" + micSinkName}, &r); err != nil {
			t.Fatal(err)
		}
	})
	s2 := mustOpen(t)
	defer s2.Close()
	if got := micOwners(t); len(got) != 0 {
		t.Fatalf("无标识的旧残留应在 Open 时清掉，实际 %v", got)
	}
}

// 服务器重启：采集/播放/虚拟麦克风自动恢复，声音重新流通；长时间断开期间明确报告中断、不卡死。
func TestSandboxServerRestart(t *testing.T) {
	env := sandbox(t)
	sys := mustOpen(t)
	defer sys.Close()

	sink, err := sys.VirtualMic()
	if err != nil {
		t.Fatal(err)
	}
	pl, err := sys.Play(sink, 16000, "voxtest → 虚拟麦克风")
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	stop := make(chan struct{})
	defer close(stop)
	go playTone(pl.Write, stop)

	var micLoud, progLoud loudCounter
	capM, err := sys.CaptureDevice(micSourceName, 16000, micLoud.onData)
	if err != nil {
		t.Fatal(err)
	}
	defer capM.Close()

	helper(t, "tone")
	progID := os.Args[0] // 子进程是同一个二进制，程序 ID 取 application.process.binary
	waitFor(t, 5*time.Second, "列表里出现发声程序", func() bool {
		ps, _ := sys.Programs()
		for _, p := range ps {
			if p.ID == progID {
				return true
			}
		}
		return false
	})
	capP, err := sys.CaptureProgram(progID, 16000, progLoud.onData)
	if err != nil {
		t.Fatal(err)
	}
	defer capP.Close()

	flowing := func(what string) {
		t.Helper()
		m0, p0 := micLoud.n.Load(), progLoud.n.Load()
		ok := func() bool { return micLoud.n.Load()-m0 > 10 && progLoud.n.Load()-p0 > 10 }
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !ok(); {
			time.Sleep(50 * time.Millisecond)
		}
		if !ok() {
			t.Fatalf("%s：虚拟麦克风路径 +%d 片，按程序采集 +%d 片（各需 >10）", what, micLoud.n.Load()-m0, progLoud.n.Load()-p0)
		}
	}
	healthy := func() bool { return pl.Health() == nil && capM.Health() == nil && capP.Health() == nil }
	var brokenSeen atomic.Int32
	for _, h := range []interface{ OnHealth(func()) }{pl, capM, capP} {
		h.OnHealth(func() {
			if !healthy() {
				brokenSeen.Add(1)
			}
		})
	}

	flowing("初始：声音输出 → 虚拟麦克风 → 采集，程序声音 → 按程序采集，都有声音")

	// 1. 快速重启（systemctl restart 的效果）
	start := time.Now()
	env.run("restart")
	waitFor(t, 5*time.Second, "发现中断", func() bool { return brokenSeen.Load() > 0 })
	waitFor(t, 15*time.Second, "全部恢复", healthy)
	t.Logf("重启后 %v 恢复", time.Since(start).Round(100*time.Millisecond))
	if got := micOwners(t); len(got) != 2 || got[0] != sys.owner {
		t.Fatalf("重启后虚拟麦克风应由本实例重建，实际 %v", got)
	}
	flowing("重启后声音重新流通")

	// 2. 长时间断开：明确报告、请求立刻失败而不是挂住；恢复后照常
	env.run("down")
	waitFor(t, 5*time.Second, "停服后报告中断", func() bool { return !healthy() })
	if err := capM.Health(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("中断原因应为 ErrDisconnected，实际 %v", err)
	}
	time.Sleep(3 * time.Second)
	t0 := time.Now()
	if _, err := sys.Programs(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("断开期间列表应报 ErrDisconnected，实际 %v", err)
	}
	if _, err := sys.Play("", 16000, "x"); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("断开期间开播放应报 ErrDisconnected，实际 %v", err)
	}
	if d := time.Since(t0); d > 500*time.Millisecond {
		t.Fatalf("断开期间请求耗时 %v，应立即失败", d)
	}
	pl.Write(make([]byte, 640)) // 中断期间写入不阻塞
	env.run("up")
	waitFor(t, 15*time.Second, "服务回来后全部恢复", healthy)
	flowing("长时间断开恢复后声音重新流通")
}

// 启动时音频服务还没起来（App 比 PipeWire 先启动、或服务挂着）：OpenBackground 不失败、不挂住，
// 状态明确报 ErrDisconnected，请求立刻失败；服务起来后自动连上、通知状态变化，之后照常工作。
func TestSandboxOpenBackgroundBeforeServer(t *testing.T) {
	env := sandbox(t)
	env.run("down")
	t.Cleanup(func() {
		if !hasServer() {
			env.run("up")
		}
	})

	t0 := time.Now()
	sys := OpenBackground()
	defer sys.Close()
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("服务不在时 OpenBackground 耗时 %v，应立即返回", d)
	}
	if err := sys.Status(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("服务不在时 Status 应为 ErrDisconnected，实际 %v", err)
	}
	if _, err := sys.VirtualMic(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("服务不在时建虚拟麦克风应报 ErrDisconnected，实际 %v", err)
	}
	var changes atomic.Int32
	sys.OnStatus(func() { changes.Add(1) })

	env.run("up")
	waitFor(t, 10*time.Second, "服务起来后自动连上", func() bool { return sys.Status() == nil })
	waitFor(t, time.Second, "收到状态变化通知", func() bool { return changes.Load() > 0 })
	if _, err := sys.VirtualMic(); err != nil {
		t.Fatalf("连上后建虚拟麦克风：%v", err)
	}
	if got := micOwners(t); len(got) != 2 || got[0] != sys.owner {
		t.Fatalf("虚拟麦克风应由本实例建，实际 %v", got)
	}

	// 连上之后再断：同样报告并通知
	n := changes.Load()
	env.run("down")
	waitFor(t, 5*time.Second, "停服后报告断开", func() bool { return errors.Is(sys.Status(), ErrDisconnected) })
	if changes.Load() == n {
		t.Fatal("断开时没有状态变化通知")
	}
	env.run("up")
	waitFor(t, 15*time.Second, "再次连上", func() bool { return sys.Status() == nil })
	waitFor(t, 5*time.Second, "虚拟麦克风重建", func() bool { return hasSource(t, micSourceName) })
}

func hasServer() bool {
	c, err := pulse.NewClient()
	if err != nil {
		return false
	}
	c.Close()
	return true
}
