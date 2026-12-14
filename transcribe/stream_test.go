package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// liveASR 是测试用的实时识别 driver：每收到一帧音频就把「这句话」改一次（半句快照），
// 输入关闭时定稿这一句、再出一句定稿的，然后结束。收到的音频记进 got，用来核对一个字节不差。
type liveASR struct {
	mu      sync.Mutex
	got     []byte
	hold    chan struct{} // 非空时先等它关闭再读输入（模拟握手慢、模型跟不上）
	ended   chan error    // Run 返回时送出 ctx 的错误
	turnErr bool          // 定稿前报一轮出错
}

func (d *liveASR) Open(json.RawMessage) (contract.Model, error) { return d, nil }

func (d *liveASR) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.Duplex}, Transcribe: &contract.Transcribe{AutoLanguage: true, AnyLanguage: true},
		AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}}
}

func liveCaption(id, text string, final bool) contract.Frame {
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionSource, ID: id, Text: text, Final: final})
	return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
}

func (d *liveASR) Run(ctx context.Context, c contract.Call) (err error) {
	defer func() {
		if d.ended != nil {
			d.ended <- ctx.Err()
		}
	}()
	if c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	if d.hold != nil {
		select {
		case <-d.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	words := []rune("你好世界今天天气不错我们出去走走吧")
	n := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				if d.turnErr {
					if err := c.Out.Put(ctx, contract.TurnEnd{Reason: contract.TurnError, Code: "InternalError", Message: "一句没认出来"}.Frame()); err != nil {
						return err
					}
				}
				for _, f := range []contract.Frame{liveCaption("a", "你好。", true), liveCaption("a", "改了", false), liveCaption("b", "再见。", true)} {
					if err := c.Out.Put(ctx, f); err != nil {
						return err
					}
				}
				return nil
			}
			d.mu.Lock()
			d.got = append(d.got, f.Data...)
			d.mu.Unlock()
			n++
			// 同一句反复改：快照里的字数跟着收到的帧数变，重复的快照也发（预览要去重）。
			text := string(words[:min(n, len(words))])
			for range 2 {
				if err := c.Out.Put(ctx, liveCaption("a", text, false)); err != nil {
					return err
				}
			}
		}
	}
}

var liveDrivers atomic.Int32

func liveTenant(t *testing.T, d *liveASR) *engine.Tenant {
	t.Helper()
	name := fmt.Sprintf("test-live-%d", liveDrivers.Add(1)) // 每个测试一个 driver（-count 多跑也不重名）
	contract.Register(name, d)
	eng := engine.New(nil)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "x", Profiles: map[string]engine.Profile{
		"live": {Driver: name}, "unary": {Driver: "test-captions"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

// 正常路径：随录随送（攒满 100 ms 一帧）、音频一个字节不差、预览只在变化时报、最后只拼定稿句。
func TestStream(t *testing.T) {
	d := &liveASR{}
	ten := liveTenant(t, d)
	var mu sync.Mutex
	var parts []Partial
	s, err := Stream(context.Background(), ten, "live", StreamOptions{OnPartial: func(p Partial) {
		mu.Lock()
		parts = append(parts, p)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	pcm := pattern(16000 * 2)                  // 1 秒
	for off := 0; off < len(pcm); off += 640 { // 录音线程 20 ms 一片
		s.Write(pcm[off:min(off+640, len(pcm))])
	}
	s.Write(pattern(100)[:100]) // 不满一帧的尾巴在 Close 时送出
	s.Close()
	s.Close()
	s.Write([]byte{1, 2}) // 关了之后再写：什么也不做
	res, err := s.Wait(context.Background())
	if err != nil || res.Text != "你好。再见。" {
		t.Fatalf("结果：%q %v", res.Text, err)
	}
	d.mu.Lock()
	got := d.got
	d.mu.Unlock()
	if !bytes.Equal(got, append(append([]byte(nil), pcm...), pattern(100)...)) {
		t.Fatalf("模型收到的音频不对：%d 字节", len(got))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(parts) < 5 || parts[0].Text != "你" || parts[0].Final != "" {
		t.Fatalf("预览：%+v", parts)
	}
	for i := 1; i < len(parts); i++ {
		if parts[i] == parts[i-1] {
			t.Fatalf("重复的预览：%+v", parts[i])
		}
	}
	if p := parts[len(parts)-1]; p.Text != "你好。再见。" || p.Final != "你好。再见。" {
		t.Fatalf("最后一个预览：%+v", p)
	}
	for _, p := range parts {
		if !strings.HasPrefix(p.Text, p.Final) {
			t.Fatalf("定稿部分应当是全文的开头：%+v", p)
		}
	}
}

// 取消：上游会话随之取消（模型看到 ctx 结束），Wait 报错不出结果；ctx 结束同理。
func TestStreamCancel(t *testing.T) {
	d := &liveASR{ended: make(chan error, 2)}
	ten := liveTenant(t, d)
	s, err := Stream(context.Background(), ten, "live", StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.Write(pattern(6400))
	s.Cancel()
	if _, err := s.Wait(context.Background()); err == nil {
		t.Fatal("取消后不该有结果")
	}
	if err := <-d.ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("模型应当被取消：%v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s, err = Stream(ctx, ten, "live", StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.Write(pattern(6400))
	cancel()
	if _, err := s.Wait(context.Background()); err == nil {
		t.Fatal("ctx 结束后不该有结果")
	}
	if err := <-d.ended; err == nil {
		t.Fatal("模型应当被取消")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	s, _ = Stream(context.Background(), ten, "live", StreamOptions{})
	if _, err := s.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait 的 ctx 到点：%v", err)
	}
}

// 模型跟不上、音频帧被丢：不交出缺字的结果，报 ErrDropped 让调用方改用整段识别。
func TestStreamDropped(t *testing.T) {
	d := &liveASR{hold: make(chan struct{})}
	ten := liveTenant(t, d)
	s, err := Stream(context.Background(), ten, "live", StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.Write(pattern(16000 * 2 * 8)) // 8 秒 = 80 帧，超过会话的音频队列
	s.Close()
	close(d.hold)
	if _, err := s.Wait(context.Background()); !errors.Is(err, ErrDropped) {
		t.Fatalf("应当报丢帧：%v", err)
	}
}

// 某一轮出错：整体报错（调用方改用整段识别），不交出缺句的结果。不能实时识别的模型直接报错。
func TestStreamErrors(t *testing.T) {
	d := &liveASR{turnErr: true}
	ten := liveTenant(t, d)
	s, err := Stream(context.Background(), ten, "live", StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.Write(pattern(3200))
	s.Close()
	if _, err := s.Wait(context.Background()); err == nil || !strings.Contains(err.Error(), "一句没认出来") {
		t.Fatalf("一轮出错：%v", err)
	}
	if _, err := Stream(context.Background(), ten, "unary", StreamOptions{}); !errors.Is(err, contract.ErrBadInput) {
		t.Fatalf("只能整段识别的模型：%v", err)
	}
	if _, err := Stream(context.Background(), ten, "nope", StreamOptions{}); !errors.Is(err, engine.ErrUnknownProfile) {
		t.Fatalf("没有的 profile：%v", err)
	}
}
