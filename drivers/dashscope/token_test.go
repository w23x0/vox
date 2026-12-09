package dashscope

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

// 签临时 Key：POST /api/v1/tokens?expire_in_seconds=N，Bearer 永久 Key，响应样例抄自文档。
func TestIssueTemporaryKey(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.RequestURI() + " " + r.Header.Get("Authorization")
		w.Write([]byte(`{"token":"st-****","expires_at":1744080369}`))
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"` + srv.URL + `","api_key":"sk-long"}`))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if got != "POST /api/v1/tokens?expire_in_seconds=1800 Bearer sk-long" { // 一小时夹到文档上限 1800 秒
		t.Fatalf("request %q", got)
	}
	var tc tokenConfig
	if err := json.Unmarshal(tok.Config, &tc); err != nil || tc.Token != "st-****" || tc.Endpoint != srv.URL || strings.Contains(string(tok.Config), "sk-long") {
		t.Fatalf("config %s (%v)", tok.Config, err)
	}
	if !tok.ExpiresAt.Equal(time.Unix(1744080369, 0)) {
		t.Fatalf("expires %v", tok.ExpiresAt)
	}
}

func TestIssueTemporaryKeyRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"902fee3b-f7f0-9a8c-96a1-6b4ea25af114"}`))
	}))
	defer srv.Close()
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"` + srv.URL + `","api_key":"sk-bad"}`))
	_, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{})
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamAuth || ue.Code != "InvalidApiKey" {
		t.Fatalf("err %v", err)
	}
	// 对话模型不签（节点之间只用实时模型）。
	chat, _ := Driver{}.Open(json.RawMessage(`{"model":"qwen-flash","api_key":"k"}`))
	if _, ok := chat.(contract.TokenIssuer); ok {
		t.Fatal("chat model must not issue tokens")
	}
}

// 用临时 Key 连实时翻译：和永久 Key 一样放进 Authorization: Bearer（收不收要等账号能用再核实）。
func TestOpenTokenConnects(t *testing.T) {
	greeting := []string{`{"event_id":"e0","type":"session.created","session":{"id":"sess_1"}}`}
	fake := wsfake.New(t, greeting, func(msg map[string]any) []string {
		switch msg["type"] {
		case "session.update":
			return []string{`{"event_id":"e1","type":"session.updated","session":{}}`}
		case "session.finish":
			return []string{`{"event_id":"e2","type":"session.finished"}`}
		}
		return nil
	}, nil)
	m, err := Driver{}.OpenToken(json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"` + fake.URL + `","token":"st-abc"}`))
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan contract.Frame)
	close(in)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Run(ctx, contract.Call{Mode: contract.Duplex, In: in, Out: wsfake.NewSink(), Report: func(contract.Usage) {}}); err != nil {
		t.Fatal(err)
	}
	if fake.Header().Get("Authorization") != "Bearer st-abc" {
		t.Fatalf("headers %v", fake.Header())
	}
}

func TestOpenTokenRejects(t *testing.T) {
	for _, raw := range []string{
		`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"https://dashscope.aliyuncs.com","token":"st-x","api_key_env":"DASHSCOPE_API_KEY"}`,
		`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"http://192.168.0.5","token":"st-x"}`,
		`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"https://dashscope.aliyuncs.com","token":"sk-long"}`,
		`{"model":"qwen-flash","endpoint":"https://dashscope.aliyuncs.com","token":"st-x"}`,
	} {
		if _, err := (Driver{}).OpenToken(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
