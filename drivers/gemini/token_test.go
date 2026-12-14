package gemini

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

// 签令牌：请求按文档（POST /v1beta/auth_tokens，x-goog-api-key，uses=1，只锁模型），响应取 name。
func TestIssueToken(t *testing.T) {
	var gotPath, gotKey string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey = r.Method+" "+r.URL.Path, r.Header.Get("X-Goog-Api-Key")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Write([]byte(`{"name":"auth_tokens/abc123","uses":1}`))
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(`{"model":"gemini-4-live-translate","endpoint":"` + srv.URL + `","api_key":"long-key"}`))
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	tok, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /v1beta/auth_tokens" || gotKey != "long-key" {
		t.Fatalf("request %s key %q", gotPath, gotKey)
	}
	setup, _ := body["bidiGenerateContentSetup"].(map[string]any)
	if body["uses"] != float64(1) || body["fieldMask"] != "model" || setup["model"] != "models/gemini-4-live-translate" {
		t.Fatalf("body %v", body)
	}
	start, err := time.Parse(time.RFC3339, body["newSessionExpireTime"].(string))
	if err != nil || start.Before(before.Add(50*time.Second)) || start.After(before.Add(70*time.Second)) {
		t.Fatalf("newSessionExpireTime %v (%v)", body["newSessionExpireTime"], err)
	}
	if strings.Contains(string(tok.Config), "long-key") {
		t.Fatal("long-term key leaked into the token config")
	}
	var tc tokenConfig
	if err := json.Unmarshal(tok.Config, &tc); err != nil || tc.Token != "auth_tokens/abc123" || !tc.Translate || tc.APIVersion != "v1beta" {
		t.Fatalf("config %s (%v)", tok.Config, err)
	}
}

func TestIssueTokenError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`))
	}))
	defer srv.Close()
	m, _ := Driver{}.Open(json.RawMessage(`{"model":"gemini-4-live","endpoint":"` + srv.URL + `","api_key":"k"}`))
	_, err := m.(contract.TokenIssuer).IssueToken(context.Background(), contract.TokenOptions{})
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission {
		t.Fatalf("err %v", err)
	}
}

// 用令牌连：BidiGenerateContentConstrained + Authorization: Token，不带 x-goog-api-key。
func TestOpenTokenConnects(t *testing.T) {
	srv := wsfake.New(t, nil, reply(nil), nil)
	raw := `{"model":"gemini-4-live","endpoint":"` + srv.URL + `","api_version":"v1beta","translate":false,"token":"auth_tokens/xyz"}`
	m, err := Driver{}.OpenToken(json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.(contract.Describer).Spec().Upstream != "google/gemini-4-live" {
		t.Fatalf("spec %+v", m.(contract.Describer).Spec())
	}
	in := make(chan contract.Frame)
	close(in)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = m.Run(ctx, contract.Call{Mode: contract.Duplex, In: in, Out: wsfake.NewSink(), Report: func(contract.Usage) {}})
	if p := srv.Path(); p != "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContentConstrained" {
		t.Fatalf("path %s", p)
	}
	h := srv.Header()
	if h.Get("Authorization") != "Token auth_tokens/xyz" || h.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("headers %v", h)
	}
}

func TestOpenTokenRejects(t *testing.T) {
	for _, raw := range []string{
		`{"model":"m","endpoint":"https://generativelanguage.googleapis.com","token":"auth_tokens/x","api_key_env":"GEMINI_API_KEY"}`, // 不认识的字段
		`{"model":"m","endpoint":"http://192.168.1.10","token":"auth_tokens/x"}`,                                                      // 局域网 http
		`{"model":"m","endpoint":"https://generativelanguage.googleapis.com","token":"AIza-long-key"}`,                                // 不是短期令牌
		`{"endpoint":"https://generativelanguage.googleapis.com","token":"auth_tokens/x"}`,                                            // 没有模型
	} {
		if _, err := (Driver{}).OpenToken(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestDelegationRequiresMatchingRestrictedModel(t *testing.T) {
	target := contract.TranslationTarget{Driver: "gemini", Model: "gemini-4-live-translate", Endpoint: defaultEndpoint, APIVersion: defaultAPIVersion}
	driver := Driver{}
	original := tokenConfig{Model: target.Model, Endpoint: target.Endpoint, APIVersion: target.APIVersion, Translate: true, Token: "auth_tokens/one"}
	for _, change := range []func(*tokenConfig){
		func(c *tokenConfig) { c.Model = "other-live-translate" },
		func(c *tokenConfig) { c.Translate = false },
		func(c *tokenConfig) { c.Transcribe = true },
		func(c *tokenConfig) { c.APIVersion = "v1alpha" },
		func(c *tokenConfig) { c.Endpoint = "https://other.invalid" },
		func(c *tokenConfig) { c.Token = "long-key" },
		func(c *tokenConfig) { c.Token = "auth_tokens/" },
		func(c *tokenConfig) { c.Token = "auth_tokens/a\rb" },
	} {
		cfg := original
		change(&cfg)
		raw, _ := json.Marshal(cfg)
		if value, err := driver.ExportTranslationToken(target, raw); err == nil || value != "" {
			t.Fatalf("unrestricted grant exported")
		}
	}
	for _, token := range []string{"", "long-key", "auth_tokens/", "auth_tokens/a\n"} {
		if _, err := driver.ImportTranslationToken(target, token); err == nil {
			t.Fatal("unexpected grant accepted")
		}
	}
}
