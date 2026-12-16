package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

// 同一注册能力既可以作为最终结果，也可以是另一份订阅的中间步骤。
func testProcessor(in, out routing.Info, delay time.Duration, active *atomic.Int32) Processor {
	return Processor{Input: in, Output: out, Run: func(ctx context.Context, frames <-chan contract.Frame, emit func(contract.Frame) error) error {
		active.Add(1)
		defer active.Add(-1)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case f := <-frames:
				time.Sleep(delay)
				result := contract.Text(string(f.Data))
				if out.Kind == routing.Voice {
					result = contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: f.Data}
				}
				if err := emit(result); err != nil {
					return err
				}
			}
		}
	}}
}

func TestDemandSelectsOnlyApprovedProcessors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		image := routing.Info{Kind: routing.Image}
		text := routing.Info{Kind: routing.Text, Language: "zh"}
		voice := routing.Info{Kind: routing.Voice, Language: "zh"}
		var readers, speakers atomic.Int32
		read := testProcessor(image, text, 0, &readers)
		speak := testProcessor(text, voice, 0, &speakers)
		speak.OutputRate = 16000
		processors := map[string]Processor{"read": read, "speak": speak}
		c, err := New(Options{ConfigDir: t.TempDir(), Processors: processors})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		clear(processors) // 已注册的能力不受调用方后续修改影响。
		h := c.plugins
		reader := textReceiver(t, h, "reader", plugin.Local)
		player := textReceiver(t, h, "player", plugin.Private)
		player.p.manifest.Outputs[0].Kind = "voice"
		if err := h.receive(player, plugin.Message{Op: "subscribe", ID: "read", Target: "personal"}); err != nil {
			t.Fatal(err)
		}
		src := h.openStream(StreamInfo{Kind: "image", Provider: "camera"}, routing.Source{})
		bind := func(id string, r *process, names ...string) error {
			h.mu.Lock()
			rev := r.requests["read"].revision
			h.mu.Unlock()
			data, _ := json.Marshal(outputBinding{ID: id, Port: "read", Revision: rev, Stream: src.ID, Processors: names})
			_, err := c.Call("bindOutput", data)
			return err
		}
		for _, names := range [][]string{nil, {"read"}, {"speak"}, {"missing"}, {"read", "read", "speak"}} {
			if err := bind("player", player, names...); err == nil {
				t.Fatal("unapproved path", names)
			}
		}
		if readers.Load() != 0 || speakers.Load() != 0 {
			t.Fatal("started before approval")
		}
		if err := bind("player", player, "speak", "read"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if readers.Load() != 1 || speakers.Load() != 1 || len(h.snapshot().Streams) != 2 {
			t.Fatal("intermediate text exposed or missing processor")
		}
		if err := bind("reader", reader, "read"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if readers.Load() != 1 || len(h.snapshot().Streams) != 3 {
			t.Fatal("did not reuse input processing")
		}
		h.mu.Lock()
		h.publish(src, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("ok")})
		h.mu.Unlock()
		synctest.Wait()
		if got := <-reader.out; string(got.msg.Value) != `"ok"` {
			t.Fatal(got)
		}
		if got := <-player.out; string(got.msg.Value) != `"b2s="` || got.msg.Rate != 16000 {
			t.Fatal(got)
		}
		h.mu.Lock()
		h.stopLocked(reader.p)
		h.mu.Unlock()
		synctest.Wait()
		if readers.Load() != 1 || len(h.snapshot().Streams) != 2 {
			t.Fatal("shared step interrupted or still exposed")
		}
		h.mu.Lock()
		h.stopLocked(player.p)
		h.mu.Unlock()
		synctest.Wait()
		if readers.Load() != 0 || speakers.Load() != 0 || len(h.snapshot().Streams) != 1 {
			t.Fatal("plugin stop did not cancel processing")
		}
	})
}

func TestDemandMeasuresAndReusesOnlyThisSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		defer h.close()
		a := textReceiver(t, h, "a", plugin.Local)
		b := textReceiver(t, h, "b", plugin.Private)
		image := routing.Info{Kind: routing.Image}
		text := routing.Info{Kind: routing.Text, Language: "zh"}
		var starts atomic.Int32
		fast := testProcessor(image, text, 2*time.Millisecond, &starts).transform("fast")
		slow := testProcessor(image, text, 40*time.Millisecond, &starts).transform("slow")
		s := h.openStream(StreamInfo{Kind: "image"}, routing.Source{})
		other := h.openStream(StreamInfo{Kind: "image"}, s.source)
		bind := func(r *process, input *liveStream, permitted ...localTransform) RequestInfo {
			t.Helper()
			h.mu.Lock()
			rev := r.requests["read"].revision
			h.mu.Unlock()
			var id uint64
			if input != nil {
				id = input.ID
			}
			if err := h.bind(r.p.manifest.ID, "read", rev, id, permitted...); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			h.mu.Lock()
			defer h.mu.Unlock()
			return r.requests["read"].info()
		}
		for _, tr := range []localTransform{slow, fast} {
			bind(a, s, tr)
			h.mu.Lock()
			h.publish(s, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("sample")})
			h.mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			<-a.out
			bind(a, nil)
			<-a.out
		}
		chosen := bind(a, s, slow, fast)
		if !strings.Contains(chosen.Reason, "fast") || chosen.Input != s.ID {
			t.Fatal("real first output did not affect choice", chosen)
		}
		if got := bind(b, s, slow, fast); got.Stream != chosen.Stream || starts.Load() != 1 {
			t.Fatal(got)
		}
		// 没有获准使用 fast 时不可因共享而使用它。
		if got := bind(b, s, slow); got.Stream == chosen.Stream || !strings.Contains(got.Reason, "slow") {
			t.Fatal(got)
		}
		bind(a, nil)
		if got := bind(a, s, fast, slow); got.Stream != b.requests["read"].stream || starts.Load() != 1 {
			t.Fatal("duplicate call", got)
		}
		if got := bind(b, other, slow, fast); !strings.Contains(got.Reason, "slow") {
			t.Fatal("different source inherited timing", got)
		}
	})
}

func TestDemandRevokedWhileOpening(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	r := textReceiver(t, h, "reader", plugin.Private)
	s := h.openStream(StreamInfo{Kind: "image"}, routing.Source{})
	rev := r.requests["read"].revision
	tr := new(imageReader).transform()
	opened := make(chan struct{})
	tr.open = func(ctx context.Context, _ <-chan contract.Frame, _ func(contract.Frame) error) (localRun, error) {
		close(opened)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	done := make(chan error, 1)
	go func() { done <- h.bind("reader", "read", rev, s.ID, tr) }()
	<-opened
	h.mu.Lock()
	err := h.receive(r, plugin.Message{Op: "subscribe", ID: "read", Target: "another"})
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := h.bind("reader", "read", rev, s.ID, tr); err == nil {
		t.Fatal("stale grant")
	}
	w := h.snapshot()
	if len(w.Streams) != 1 || w.Plugins[0].Requests[0].Stream != 0 {
		t.Fatal("old request survived", w)
	}
}

func TestDemandRateAndRevokedInput(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	r := textReceiver(t, h, "receiver", plugin.Private)
	r.inputs = map[string]*liveStream{}
	r.p.manifest.Inputs = []plugin.Port{{ID: "mic", Kind: "voice"}}
	r.p.manifest.Outputs[0].Kind = "voice"
	r.p.manifest.Outputs[0].Language = ""
	open := func(serial uint64) {
		if err := h.receive(r, plugin.Message{Op: "open", ID: "mic", Stream: serial, Rate: 16000}); err != nil {
			t.Fatal(err)
		}
	}
	open(7)
	request := plugin.Message{Op: "subscribe", ID: "read", Stream: 7, Rate: 48000}
	if err := h.receive(r, request); err != nil {
		t.Fatal(err)
	}
	req := r.requests["read"].info()
	if req.Input != r.inputs["mic"].ID || req.Rate != 48000 {
		t.Fatal(req)
	}
	if err := h.bind("receiver", "read", req.Revision, req.Input); err == nil {
		t.Fatal("采样率不符仍推送")
	}
	request.Rate = 16000
	if err := h.receive(r, request); err != nil {
		t.Fatal(err)
	}
	req = r.requests["read"].info()
	if err := h.bind("receiver", "read", req.Revision, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.bind("receiver", "read", req.Revision, req.Input); err == nil {
		t.Fatal("撤销前的授权仍然可用")
	}
	if err := h.bind("receiver", "read", r.requests["read"].revision, req.Input); err != nil {
		t.Fatal(err)
	}
	open(8)
	if len(r.requests) != 0 || len(r.out) != 1 || (<-r.out).msg.Op != "end" {
		t.Fatal("同名来源继承了旧订阅")
	}
}
