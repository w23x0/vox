package pipeline

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

type memoryDevice struct {
	closed int
	pcm    []byte
}

func (d *memoryDevice) Health() error   { return nil }
func (d *memoryDevice) OnHealth(func()) {}
func (d *memoryDevice) Close()          { d.closed++ }
func (d *memoryDevice) Write(b []byte)  { d.pcm = append(d.pcm, b...) }

func frame(data ...byte) contract.Frame {
	return contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: data}
}

func await(t *testing.T, p *Pipeline) error {
	t.Helper()
	select {
	case <-p.Done():
		return p.Wait()
	case <-time.After(3 * time.Second):
		p.Stop()
		t.Fatal("流水线未退出")
		return nil
	}
}

// 两次独立开启，即使是相同采样率，也只认各自绑定的输入通道和接收端。
func TestDirectScopedOutputs(t *testing.T) {
	a, b := make(chan contract.Frame, 1), make(chan contract.Frame, 1)
	start := func(ch <-chan contract.Frame) (*Pipeline, *memoryDevice, *queue.Queue) {
		player := &memoryDevice{}
		q := queue.New(queue.Reliable, 2)
		p, err := StartPlan(t.Context(), Plan{
			Input: Frames(32000, ch), Process: Direct(32000),
			Outputs: []Output{To(routing.Voice, q), Play(func(rate int) (Player, error) {
				if rate != 32000 {
					t.Fatal(rate)
				}
				return player, nil
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Stop)
		return p, player, q
	}
	pa, da, qa := start(a)
	pb, db, qb := start(b)
	a <- frame(1, 2)
	b <- frame(3, 4)
	close(a)
	close(b)
	for _, c := range []struct {
		p    *Pipeline
		d    *memoryDevice
		q    *queue.Queue
		want []byte
	}{
		{pa, da, qa, []byte{1, 2}}, {pb, db, qb, []byte{3, 4}},
	} {
		if err := await(t, c.p); err != nil {
			t.Fatal(err)
		}
		c.p.Stop()
		if c.d.closed != 1 || !bytes.Equal(c.d.pcm, c.want) || len(c.q.C()) != 1 || !bytes.Equal((<-c.q.C()).Data, c.want) {
			t.Fatalf("跨流交付、漏帧或重复关闭: %+v", c.d)
		}
	}
}

func echoTenant(t *testing.T) *engine.Tenant {
	t.Helper()
	eng := engine.New(nil)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	tenant, err := eng.AddTenant(engine.TenantConfig{ID: "sandbox", Profiles: map[string]engine.Profile{
		"recognize": {Driver: "echo", Config: []byte(`{"asr":true}`)},
		"loop":      {Driver: "echo", Config: []byte(`{"audio":{"rate":16000,"codec":"pcm16","channels":1},"ready":true}`)},
		"other":     {Driver: "echo", Config: []byte(`{"usage":{"input_tokens":1},"audio":{"rate":16000,"codec":"pcm16","channels":1},"ready":true}`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return tenant
}

// 同一个入口也能接收底座的双向识别会话，不依赖翻译能力或源/目标语种。
func TestComposeRecognitionAndCaptionRoles(t *testing.T) {
	tenant := echoTenant(t)
	ch := make(chan contract.Frame, 80)
	for range cap(ch) {
		ch <- frame(make([]byte, 320)...)
	}
	close(ch)
	var all []contract.Caption
	target := queue.New(queue.Reliable, 1)
	out := To(routing.Captions, target)
	out.Role = contract.CaptionTarget
	calls := 0
	p, err := StartPlan(t.Context(), Plan{
		Input: Frames(16000, ch),
		Process: Process{Open: func(ctx context.Context, want routing.Content, reliable bool) (*engine.Session, error) {
			calls++
			if want != routing.Captions || !reliable {
				t.Fatalf("want=%v reliable=%v", want, reliable)
			}
			return tenant.Open(ctx, engine.OpenOptions{Profile: "recognize", Mode: contract.Duplex, ReliableAudio: reliable})
		}},
		Outputs: []Output{out, Captions(contract.CaptionSource, func(c contract.Caption) { all = append(all, c) })},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := await(t, p); err != nil {
		t.Fatal(err)
	}
	// 输入超过底座实时队列容量也不能丢。关闭后还要收最后一条定稿。
	if len(all) != 81 || !all[80].Final || len(target.C()) != 0 || calls != 1 || len(tenant.Sessions()) != 0 {
		t.Fatalf("收到 %d 条，译文 %d 条，打开 %d 次", len(all), len(target.C()), calls)
	}
}

func TestCaptureAndModelOutput(t *testing.T) {
	tenant := echoTenant(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	capture := &memoryDevice{}
	output := queue.New(queue.Reliable, 2)
	var push func([]byte)
	p, err := StartPlan(ctx, Plan{
		Input: Capture(func(rate int, onData func([]byte)) (Device, error) {
			if rate != 16000 {
				t.Fatal(rate)
			}
			push = onData
			buf := []byte{10, 20}
			push(buf)
			clear(buf) // 模拟插件复用缓存
			return capture, nil
		}),
		Process: Process{Open: func(ctx context.Context, want routing.Content, reliable bool) (*engine.Session, error) {
			if want != routing.Voice || reliable {
				t.Fatalf("want=%v reliable=%v", want, reliable)
			}
			return tenant.Open(ctx, engine.OpenOptions{Profile: "loop", Mode: contract.Duplex})
		}},
		Outputs: []Output{To(routing.Voice, output)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	select {
	case f := <-output.C():
		if !slices.Equal(f.Data, []byte{10, 20}) || f.Seq != 1 {
			t.Fatalf("%+v", f)
		}
	case <-time.After(time.Second):
		t.Fatal("没有收到模型回环输出")
	}
	revoked := errors.New("原插件会话已撤权")
	cancel(revoked)
	if !errors.Is(await(t, p), revoked) || capture.closed != 1 {
		t.Fatalf("收尾: err=%v close=%d", p.Wait(), capture.closed)
	}
	push([]byte{1, 2})
	if len(output.C()) != 0 || len(tenant.Sessions()) != 0 {
		t.Fatal("撤权后仍在交付")
	}
}

func TestInvalidPlanAndStartupCleanup(t *testing.T) {
	tenant := echoTenant(t)
	opened := 0
	input := Capture(func(int, func([]byte)) (Device, error) { opened++; return &memoryDevice{}, nil })
	sink := queue.New(queue.Reliable, 1)
	for _, plan := range []Plan{
		{Input: input, Process: Direct(16000)},
		{Input: input, Process: Direct(16000), Outputs: []Output{To(routing.Captions, sink)}},
		{Input: input, Process: Direct(16000), Outputs: []Output{To(routing.Voice|routing.Captions, sink)}},
		{Input: input, Process: Translate(tenant, "missing", "auto", "zh"), Outputs: []Output{To(routing.Voice, sink)}},
		{Input: input, Process: Translate(tenant, "recognize", "auto", "zh"), Outputs: []Output{To(routing.Captions, sink)}},
	} {
		if p, err := StartPlan(t.Context(), plan); err == nil {
			p.Stop()
			t.Fatal("未拒绝无效组合")
		}
	}
	if opened != 0 {
		t.Fatal("无效组合打开了音源")
	}
	d := &memoryDevice{}
	_, err := StartPlan(t.Context(), Plan{
		Input: Frames(8000, make(chan contract.Frame)),
		Process: Process{Open: func(ctx context.Context, _ routing.Content, _ bool) (*engine.Session, error) {
			return tenant.Open(ctx, engine.OpenOptions{Profile: "loop", Mode: contract.Duplex})
		}},
		Outputs: []Output{Play(func(int) (Player, error) { return d, nil })},
	})
	if err == nil || d.closed != 1 || len(tenant.Sessions()) != 0 {
		t.Fatalf("失败没有正确回收: %v, %+v", err, d)
	}
}

// 首次成功后允许重连，原输入只打开一次。模型或渠道改变时不向新配置送数据。
func TestReconnectKeepsOriginalBindings(t *testing.T) {
	t.Run("same", func(t *testing.T) { checkReconnect(t, "loop") })
	t.Run("changed", func(t *testing.T) { checkReconnect(t, "other") })
}

func checkReconnect(t *testing.T, next string) {
	tenant := echoTenant(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	opened := make(chan *engine.Session, 3)
	var push func([]byte)
	captures, attempts := 0, 0
	frames := queue.New(queue.Reliable, 4)
	p, err := StartPlan(ctx, Plan{
		Input: Capture(func(_ int, fn func([]byte)) (Device, error) {
			captures++
			push = fn
			return &memoryDevice{}, nil
		}),
		Process: Process{Open: func(ctx context.Context, _ routing.Content, _ bool) (*engine.Session, error) {
			attempts++
			profile := "loop"
			if attempts > 1 {
				profile = next
			}
			s, err := tenant.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex})
			if err == nil {
				opened <- s
			}
			return s, err
		}},
		Outputs:   []Output{To(routing.Voice, frames)},
		Reconnect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	s := <-opened
	push([]byte{1, 2})
	select {
	case <-frames.C():
	case <-ctx.Done():
		t.Fatal("首次会话没有输出")
	}
	s.Cancel()
	select {
	case s = <-opened:
	case <-ctx.Done():
		t.Fatal("模型断开后没有重连")
	}
	if next != "loop" {
		if err := await(t, p); err == nil || ctx.Err() != nil || len(tenant.Sessions()) != 0 {
			t.Fatalf("未阻止重连换模型: %v", err)
		}
		if _, ok := s.Usage(); ok || !errors.Is(s.Err(), context.Canceled) {
			t.Fatal("新会话没有在启动前取消")
		}
		return
	}
	push([]byte{3, 4})
	select {
	case f := <-frames.C():
		if !bytes.Equal(f.Data, []byte{3, 4}) {
			t.Fatal(f)
		}
	case <-ctx.Done():
		t.Fatal("重连后没有输出")
	}
	p.Stop()
	if captures != 1 || attempts != 2 {
		t.Fatalf("打开音源 %d 次，模型 %d 次", captures, attempts)
	}
}

func TestLegacyPluginDoesNotAddRecipients(t *testing.T) {
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	tenant, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"one": {Driver: "pipeline-test-captions-only"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Kind: Speak, Mic: PluginInputPrefix + "selected", Model: "one", Target: "zh", Captions: true}
	d := &memoryDevice{}
	captures := 0
	cb := Callbacks{
		PluginInput: func(name string, rate int, onData func([]byte)) (Source, error) {
			captures++
			if name != "selected" || rate != 16000 {
				t.Fatalf("选错输入: %s %d", name, rate)
			}
			onData([]byte{1, 2})
			return d, nil
		},
		TalkTo: func(context.Context, TalkRequest) (PeerTalk, error) {
			t.Error("未添加接收方却发起了连接")
			return PeerTalk{}, context.Canceled
		},
	}
	p, err := Start(nil, tenant, Models(tenant, nil), cfg, cb)
	if err != nil {
		t.Fatal(err)
	}
	p.Stop()
	if d.closed != 1 || captures != 1 {
		t.Fatalf("打开 %d 次，关闭 %d 次", captures, d.closed)
	}
	cfg.Captions = false
	cfg.Peers = []string{"chosen"}
	if p, err := Start(nil, tenant, nil, cfg, cb); err == nil {
		p.Stop()
		t.Fatal("未提供获准的本机模型却开始运行")
	}
	if captures != 1 {
		t.Fatal("没有可用模型时不应打开采集")
	}
}
