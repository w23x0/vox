package translator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/gemini"
	"github.com/w23x0/Vox/engine"
)

// 假的厂商服务和假模型。

// 收到首帧就发预览。hold 模拟厂商还在等定稿，检查中途断线是否真能取消上游。
type testModel string

func init()                                                        { contract.Register("translator-test", testModel("")) }
func (testModel) Open(raw json.RawMessage) (contract.Model, error) { return testModel(raw), nil }
func (testModel) Spec() contract.Spec {
	return contract.Spec{Upstream: "test/live", AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}, LiveTranslate: &contract.LiveTranslate{AutoSource: true, TextOnly: true, Targets: []string{"en"}}, Modes: []contract.Mode{contract.Duplex}}
}
func (m testModel) Run(ctx context.Context, c contract.Call) error {
	emit := func(final bool) error {
		b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: "one", Text: "Hi", Final: final})
		return c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
	}
	var n int64
	if m == `"metered"` {
		// 模拟取消或超额后，厂商才给出最终账单。
		defer func() { c.Report(contract.Usage{InputTokens: n, Requests: 1}) }()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-c.In:
			if !ok {
				switch m {
				case `"hold"`:
					<-ctx.Done()
					return ctx.Err()
				case `"reject"`:
					return &contract.UpstreamError{Class: contract.UpstreamPermission, Message: "fake-vendor-body", Code: "fake-secret"}
				}
				if m != `"metered"` {
					c.Report(contract.Usage{InputTokens: n})
				}
				return emit(true)
			}
			n++
			if n == 1 {
				if err := emit(false); err != nil {
					return err
				}
			}
		}
	}
}

func fakeTenant(t *testing.T, mode string) *engine.Tenant {
	cfg, _ := json.Marshal(mode)
	return testTenant(t, map[string]engine.Profile{"live": {Driver: "translator-test", Config: cfg}})
}

func dashTranslation(t *testing.T, f *room) (*engine.Tenant, *atomic.Int32) {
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

func testTenant(t *testing.T, profiles map[string]engine.Profile) *engine.Tenant {
	t.Helper()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "test", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

func geminiVendor(t *testing.T, f *room) (contract.TranslationTarget, *engine.Tenant, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var calls, grants atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/auth_tokens" {
			grants.Add(1)
			var req struct {
				Uses                     int
				FieldMask                string
				BidiGenerateContentSetup struct{ Model string }
			}
			if r.Method != "POST" || r.Header.Get("X-Goog-Api-Key") != "fake-private" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Uses != 1 || req.FieldMask != "model" || req.BidiGenerateContentSetup.Model != "models/gemini-4-live-translate" {
				t.Error("incorrect token request")
			}
			fmt.Fprint(w, `{"name":"auth_tokens/short","uses":1}`)
			return
		}
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, ".BidiGenerateContentConstrained") || r.Header.Get("Authorization") != "Token auth_tokens/short" || r.Header.Get("X-Goog-Api-Key") != "" {
			t.Error("wrong credential or endpoint")
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		read := func(want string) bool {
			_, b, err := ws.Read(f.ctx)
			if err != nil || !bytes.Contains(b, []byte(want)) {
				t.Errorf("expected %s, got %s %v", want, b, err)
				return false
			}
			return true
		}
		if !read("models/gemini-4-live-translate") {
			return
		}
		if err := wsjson.Write(f.ctx, ws, map[string]any{"setupComplete": map[string]any{}}); err != nil {
			t.Error(err)
			return
		}
		if !read("AQIDBA==") || !read("audioStreamEnd") {
			return
		}
		for _, m := range []string{
			`{"serverContent":{"inputTranscription":{"text":"hidden"},"outputTranscription":{"text":"Hi"}}}`,
			`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":7,"responseTokenCount":2}}`,
		} {
			if err := ws.Write(f.ctx, websocket.MessageText, []byte(m)); err != nil {
				t.Error(err)
				return
			}
		}
		_, _, _ = ws.Read(f.ctx)
	}))
	t.Cleanup(upstream.Close)
	target := contract.TranslationTarget{Driver: "gemini", Model: "gemini-4-live-translate", APIVersion: "v1beta", Endpoint: upstream.URL}
	cfg, _ := json.Marshal(map[string]string{"model": target.Model, "endpoint": upstream.URL, "api_key": "fake-private"})
	return target, testTenant(t, map[string]engine.Profile{"mine": {Driver: "gemini", Config: cfg}}), &calls, &grants
}
