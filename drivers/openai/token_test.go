package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

// 签令牌：两种实时协议各走各的 client_secrets 路径，body 形状对照 SDK（见 token.go 文件头）。
func TestIssueClientSecret(t *testing.T) {
	cases := []struct {
		model, path string
		session     map[string]any
	}{
		{"gpt-realtime-translate", "/v1/realtime/translations/client_secrets", map[string]any{"model": "gpt-realtime-translate"}},
		{"gpt-realtime-2", "/v1/realtime/client_secrets", map[string]any{"type": "realtime", "model": "gpt-realtime-2"}},
	}
	for _, c := range cases {
		var gotPath, gotAuth string
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotAuth = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			w.Write([]byte(`{"value":"ek_68af296e8e408191","expires_at":1756310470,"session":{"type":"realtime"}}`))
		}))
		m, err := Driver{}.Open(json.RawMessage(`{"model":"` + c.model + `","endpoint":"` + srv.URL + `/v1","api_key":"sk-long"}`))
		if err != nil {
			t.Fatal(err)
		}
		tok, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{TTL: 3 * time.Second})
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if gotPath != "POST "+c.path || gotAuth != "Bearer sk-long" {
			t.Errorf("%s: request %s auth %q", c.model, gotPath, gotAuth)
		}
		exp, _ := body["expires_after"].(map[string]any)
		if exp["anchor"] != "created_at" || exp["seconds"] != float64(10) { // 3 秒夹到 SDK 允许的下限 10 秒
			t.Errorf("%s: expires_after %v", c.model, body["expires_after"])
		}
		if got, _ := json.Marshal(body["session"]); string(got) != mustJSON(c.session) {
			t.Errorf("%s: session %s", c.model, got)
		}
		if strings.Contains(string(tok.Config), "sk-long") || !tok.ExpiresAt.Equal(time.Unix(1756310470, 0)) {
			t.Errorf("%s: token %s exp %v", c.model, tok.Config, tok.ExpiresAt)
		}
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestIssueClientSecretRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"Incorrect API key provided"}}`))
	}))
	defer srv.Close()
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gpt-realtime-translate","endpoint":"` + srv.URL + `/v1","api_key":"sk-bad"}`))
	_, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{})
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamAuth {
		t.Fatalf("err %v", err)
	}
	// 自定义地址没配密钥：没法签。
	m2, err := Driver{}.Open(json.RawMessage(`{"model":"gpt-realtime-translate","endpoint":"http://127.0.0.1:1/v1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m2.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{}); !errors.Is(err, contract.ErrNoToken) {
		t.Fatalf("no key: %v", err)
	}
	// Chat 模型没有 client secret。
	m3, _ := Driver{}.Open(json.RawMessage(`{"model":"gpt-4.1-mini","api_key":"k"}`))
	if _, ok := m3.(contract.TokenIssuer); ok {
		t.Fatal("chat model must not issue tokens")
	}
}

// 用令牌连：和用长期密钥时一样发 Authorization: Bearer，只是换成 ek_…。
func TestOpenTokenConnects(t *testing.T) {
	srv := wsfake.New(t, []string{trCreated}, trReply(), nil)
	raw := `{"model":"gpt-realtime-translate","endpoint":"` + srv.URL + `/v1","api":"translation","client_secret":"ek_abc"}`
	m, err := Driver{}.OpenToken(json.RawMessage(raw))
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
	if srv.Path() != "/v1/realtime/translations?model=gpt-realtime-translate" || srv.Header().Get("Authorization") != "Bearer ek_abc" {
		t.Fatalf("path %s headers %v", srv.Path(), srv.Header())
	}
}

func TestOpenTokenRejects(t *testing.T) {
	for _, raw := range []string{
		`{"model":"gpt-realtime-translate","endpoint":"https://api.openai.com/v1","api":"translation","client_secret":"ek_x","api_key_env":"OPENAI_API_KEY"}`,
		`{"model":"gpt-realtime-translate","endpoint":"http://10.0.0.2/v1","api":"translation","client_secret":"ek_x"}`,
		`{"model":"gpt-4.1-mini","endpoint":"https://api.openai.com/v1","api":"chat","client_secret":"ek_x"}`,
		`{"model":"gpt-realtime-translate","endpoint":"https://api.openai.com/v1","api":"translation"}`,
	} {
		if _, err := (Driver{}).OpenToken(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
