package pipeline

// 流水线在音频服务器重启下的表现。和 audio 包的沙盒测试一样，只在私有 PipeWire 沙盒里跑
// （VOX_AUDIO_SANDBOX / VOX_AUDIO_SANDBOX_CTL，见 app/audio/sandbox_linux_test.go）。
//
// 音频全部是真的：真实的采集、播放、虚拟麦克风、服务器重启。模型一侧用回环 driver（收到什么音频就原样送回、
// 一开始先发 ready），这样不消耗厂商额度，又能在输出端听到"输入的那段声音"来确认整条链路通了。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

const loopRate = 16000

type loopDriver struct{}

func (loopDriver) Open(json.RawMessage) (contract.Model, error) { return loopModel{}, nil }

type loopModel struct{}

func (loopModel) Spec() contract.Spec {
	f := &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: loopRate, Channels: 1}
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}, AudioIn: f, AudioOut: f, LiveTranslate: &contract.LiveTranslate{AutoSource: true}}
}

func (loopModel) Run(ctx context.Context, c contract.Call) error {
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				return nil
			}
			if f.Kind == contract.KindAudio {
				if err := c.Out.Put(ctx, f); err != nil {
					return err
				}
			}
		}
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("VOX_AUDIO_HELPER") == "tone" { // 充当"正在发声的程序"
		s, err := audio.Open()
		var p *audio.Player
		if err == nil {
			p, err = s.Play("", loopRate, "voxtest tone")
		}
		if err != nil {
			fmt.Println("ERR", err)
			os.Exit(1)
		}
		fmt.Println("READY")
		playTone(p.Write)
	}
	contract.Register("voxtest-loopback", loopDriver{})
	os.Exit(m.Run())
}

func playTone(write func([]byte)) {
	n := 0
	for t := time.NewTicker(20 * time.Millisecond); ; <-t.C {
		buf := make([]byte, loopRate/50*2)
		for i := 0; i < len(buf); i += 2 {
			v := int16(10000 * math.Sin(2*math.Pi*440*float64(n)/loopRate))
			buf[i], buf[i+1] = byte(v), byte(v>>8)
			n++
		}
		write(buf)
	}
}

type loud struct{ n atomic.Int64 }

func (l *loud) onData(p []byte) {
	for i := 0; i+1 < len(p); i += 2 {
		v := int16(uint16(p[i]) | uint16(p[i+1])<<8)
		if v > 3000 || v < -3000 {
			l.n.Add(1)
			return
		}
	}
}

type statusLog struct {
	mu  sync.Mutex
	all []Status
}

func (l *statusLog) add(s Status) {
	l.mu.Lock()
	l.all = append(l.all, s)
	l.mu.Unlock()
}

func (l *statusLog) since(i int) []Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Status(nil), l.all[i:]...)
}

func (l *statusLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.all)
}

func (l *statusLog) last() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.all) == 0 {
		return Status{}
	}
	return l.all[len(l.all)-1]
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

func TestSandboxPipelinesSurviveServerRestart(t *testing.T) {
	dir, ctl := os.Getenv("VOX_AUDIO_SANDBOX"), os.Getenv("VOX_AUDIO_SANDBOX_CTL")
	if dir == "" {
		t.Skip("需要私有 PipeWire 沙盒：设置 VOX_AUDIO_SANDBOX（绝不对真实音频服务器运行）")
	}
	if !strings.HasPrefix(os.Getenv("PULSE_SERVER"), "unix:"+dir) || ctl == "" {
		t.Fatalf("PULSE_SERVER=%q 不在沙盒 %q 里或缺 VOX_AUDIO_SANDBOX_CTL，拒绝运行", os.Getenv("PULSE_SERVER"), dir)
	}
	sb := func(arg string) {
		t.Helper()
		if out, err := exec.Command(ctl, dir, arg).CombinedOutput(); err != nil {
			t.Fatalf("sandbox %s: %v\n%s", arg, err, out)
		}
	}

	// "正在发声的程序"：子进程往默认输出（sandbox_speaker）播正弦
	h := exec.Command(os.Args[0], "-test.run=^$")
	h.Env = append(os.Environ(), "VOX_AUDIO_HELPER=tone")
	hout, _ := h.StdoutPipe()
	h.Stderr = os.Stderr
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Process.Kill(); _ = h.Wait() }()
	if line, _ := bufio.NewReader(hout).ReadString('\n'); strings.TrimSpace(line) != "READY" {
		t.Fatalf("helper: %q", line)
	}

	sys, err := audio.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Close()
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: map[string]engine.Profile{"loopback": {Driver: "voxtest-loopback"}}})
	if err != nil {
		t.Fatal(err)
	}

	// 放弃期限缩短到 5 秒（在流水线启动前设好）：重启场景一秒内就能恢复，长时间断开场景不用等 30 秒。
	audioGiveUp = 5 * time.Second
	var listenLog, speakLog statusLog
	logs := []*statusLog{&listenLog, &speakLog}
	start := func(log *statusLog, in Input, out Output) *Pipeline {
		t.Helper()
		p, err := StartPlan(t.Context(), Plan{Input: in, Process: Translate(ten, "loopback", "", "zh"),
			Outputs: []Output{out, Captions("", func(contract.Caption) {})}, Reconnect: true, Status: log.add})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// 程序声音：抓子进程的声音 → 回环 → 播到 sandbox_out2
	listen := start(&listenLog, Program(sys, os.Args[0]), Playback(sys, "sandbox_out2"))
	defer listen.Stop()
	// 麦克风：把 sandbox_speaker 的 monitor 当麦克风 → 回环 → 虚拟麦克风
	speak := start(&speakLog, Microphone(sys, "sandbox_speaker.monitor"), VirtualMic(sys))
	defer speak.Stop()

	// 在输出端听：另开一个 System（像 Discord 那样从虚拟麦克风录、像耳机那样从输出设备录）
	mon, err := audio.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer mon.Close()
	var outListen, outSpeak loud
	c1, err := mon.CaptureDevice("sandbox_out2.monitor", loopRate, outListen.onData)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := mon.CaptureDevice("vox_mic", loopRate, outSpeak.onData)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	running := func() bool {
		return listenLog.last().State == StateRunning && speakLog.last().State == StateRunning
	}
	flowing := func(what string) {
		t.Helper()
		a, b := outListen.n.Load(), outSpeak.n.Load()
		waitFor(t, 10*time.Second, what, func() bool { return outListen.n.Load()-a > 10 && outSpeak.n.Load()-b > 10 })
	}
	waitFor(t, 5*time.Second, "两条流水线进入 running", running)
	flowing("初始：两条流水线输出端都有声音")

	// 1. 重启：两条流水线都报告"音频服务中断"，随后回到 running，声音重新流通，没有进入 error
	marks := []int{listenLog.len(), speakLog.len()}
	sb("restart")
	waitFor(t, 15*time.Second, "重启后回到 running", func() bool {
		for i, log := range logs {
			if !slices.ContainsFunc(log.since(marks[i]), func(s Status) bool {
				return s.State == StateReconnecting && strings.Contains(s.Detail, "音频服务中断")
			}) {
				return false
			}
		}
		return running()
	})
	for i, log := range logs {
		for _, s := range log.since(marks[i]) {
			if s.State == StateError || s.State == StateStopped {
				t.Fatalf("重启期间流水线不应停止：%+v", s)
			}
		}
		t.Logf("重启期间状态：%+v", log.since(marks[i]))
	}
	flowing("重启后两条流水线输出端重新有声音")

	// 2. 长时间不回来：超过期限后明确报错并停止，而不是一直空跑
	sb("down")
	select {
	case <-listen.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("音频服务长时间断开后「程序声音」流水线没有停止")
	}
	select {
	case <-speak.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("音频服务长时间断开后「麦克风」流水线没有停止")
	}
	for _, log := range logs {
		if s := log.last(); s.State != StateError || !strings.Contains(s.Detail, "音频服务中断超过 5 秒") {
			t.Fatalf("最终状态应为明确的音频错误，实际 %+v", s)
		}
	}
	sb("up") // 留给后续测试一个可用的沙盒
}
