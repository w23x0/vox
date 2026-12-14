package captiongw_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/dashscope"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"
)

// A 的引擎和 DashScope driver 连接本机模拟上游。服务端和 B 都没有模型。
func TestLocalTranslation(t *testing.T) {
	f := setup(t)
	b := f.open(f.b, f.issue(f.route, f.b))
	a := f.open(f.a, f.issue(f.route, f.a))
	tenant, calls := dashTranslation(t, f)
	params, _ := json.Marshal(map[string]string{"target_language": a.Route().Language})
	s, err := tenant.Open(f.ctx, engine.OpenOptions{Profile: "live", Mode: contract.Duplex, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	local := s.Subscribe(queue.Reliable, 16)
	remote := s.Subscribe(queue.Reliable, 16)
	s.Start()
	if err := s.Send(f.ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2, 3, 4}}); err != nil {
		t.Fatal(err)
	}
	s.CloseInput()
	if err := a.Forward(f.ctx, remote); err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	if err := a.End(f.ctx); err != nil {
		t.Fatal(err)
	}
	var source, audio bool
	for frame := range local.C() {
		if frame.Kind == contract.KindAudio {
			audio = true
		}
		if frame.Codec == contract.CodecCaption {
			var c contract.Caption
			if err := json.Unmarshal(frame.Data, &c); err != nil {
				t.Fatal(err)
			}
			if c.Role == contract.CaptionSource {
				source = true
			}
		}
	}
	if !source || !audio || calls.Load() != 1 {
		t.Fatalf("source %v, audio %v, upstream connections %d", source, audio, calls.Load())
	}
	for i, text := range []string{"See", "See you."} {
		got, err := b.Recv(f.ctx)
		want := contract.Caption{Role: contract.CaptionTarget, ID: "t1", Ref: "s1", Text: text, Final: i == 1}
		if err != nil || got != want {
			t.Fatalf("B got %+v, %v", got, err)
		}
	}
	f.expectEnd(b, io.EOF)
	f.expectEnd(a, io.EOF)
}

func dashTranslation(t *testing.T, f *fixture) (*engine.Tenant, *atomic.Int32) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		if err = wsjson.Write(f.ctx, ws, map[string]string{"type": "session.created"}); err != nil {
			t.Error(err)
			return
		}
		for _, want := range []string{"session.update", "input_audio_buffer.append", "session.finish"} {
			var ev struct {
				Type    string
				Session struct{ Translation struct{ Language string } }
				Audio   string
			}
			if err = wsjson.Read(f.ctx, ws, &ev); err != nil || ev.Type != want {
				t.Errorf("want %s, got %v, %v", want, ev, err)
				return
			}
			switch want {
			case "session.update":
				if ev.Session.Translation.Language != "en" {
					t.Errorf("wrong target: %v", ev)
				}
				if err = wsjson.Write(f.ctx, ws, map[string]string{"type": "session.updated"}); err != nil {
					t.Error(err)
					return
				}
			case "input_audio_buffer.append":
				if ev.Audio != "AQIDBA==" {
					t.Errorf("wrong audio: %v", ev)
				}
			}
		}
		for _, event := range []string{
			`{"type":"conversation.item.input_audio_transcription.completed","item_id":"s1","transcript":"只在本机显示的原文"}`,
			`{"type":"conversation.item.created","item":{"id":"t1"},"previous_item_id":"s1"}`,
			`{"type":"response.text.delta","item_id":"t1","delta":"See"}`,
			`{"type":"response.audio.delta","delta":"Bwg="}`,
			`{"type":"response.text.done","item_id":"t1","text":"See you."}`,
			`{"type":"session.finished"}`,
		} {
			if err := ws.Write(f.ctx, websocket.MessageText, []byte(event)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	eng := engine.New(nil)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	cfg, _ := json.Marshal(map[string]string{"endpoint": upstream.URL, "model": "qwen3.8-livetranslate-flash-realtime", "api_key": "fake-test-key"})
	tenant, err := eng.AddTenant(engine.TenantConfig{ID: "A", Profiles: map[string]engine.Profile{"live": {Driver: "dashscope", Config: cfg}}})
	if err != nil {
		t.Fatal(err)
	}

	return tenant, &calls
}
