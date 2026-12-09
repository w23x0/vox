package gateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadOrCreateToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "vox", "token")
	tok, err := LoadOrCreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(tok) != 64 {
		t.Fatalf("token length %d, want 64 hex chars", len(tok))
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %04o, want 0600", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(path))
	if dst.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %04o, want 0700", dst.Mode().Perm())
	}
	again, err := LoadOrCreateToken(path)
	if err != nil || again != tok {
		t.Fatalf("second load: %q, %v; want the same token", again, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateToken(path); err == nil {
		t.Fatal("world-readable token file should be refused")
	}
}

func TestGuard(t *testing.T) {
	const tok = "secret-token"
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := Guard(ok, GuardConfig{
		Token:   tok,
		Origins: DefaultOrigins,
		Public:  func(r *http.Request) bool { return r.URL.Path == "/healthz" },
	})
	do := func(method, target string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	cases := []struct {
		name   string
		method string
		target string
		hdr    map[string]string
		want   int
	}{
		{"healthz public", "GET", "/healthz", nil, http.StatusTeapot},
		{"no token", "GET", "/v1/models", nil, http.StatusUnauthorized},
		{"wrong token", "GET", "/v1/models", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized},
		{"good token", "GET", "/v1/models", map[string]string{"Authorization": "Bearer " + tok}, http.StatusTeapot},
		{"x-api-key", "POST", "/v1/messages", map[string]string{"X-Api-Key": tok}, http.StatusTeapot},
		{"wrong x-api-key", "POST", "/v1/messages", map[string]string{"X-Api-Key": "nope"}, http.StatusUnauthorized},
		{"query token on ws", "GET", "/v1/ws?token=" + tok, nil, http.StatusTeapot},
		{"query token on plugin", "GET", "/v1/plugin/captions?token=" + tok, nil, http.StatusTeapot},
		{"query token elsewhere", "GET", "/v1/models?token=" + tok, nil, http.StatusUnauthorized},
		{"subprotocol token on realtime", "GET", "/v1/realtime", map[string]string{"Sec-WebSocket-Protocol": "realtime, " + RealtimeKeyProtocol + tok}, http.StatusTeapot},
		{"wrong subprotocol token", "GET", "/v1/realtime", map[string]string{"Sec-WebSocket-Protocol": "realtime, " + RealtimeKeyProtocol + "nope"}, http.StatusUnauthorized},
		{"subprotocol token elsewhere", "GET", "/v1/ws", map[string]string{"Sec-WebSocket-Protocol": RealtimeKeyProtocol + tok}, http.StatusUnauthorized},
		{"foreign origin", "GET", "/v1/models", map[string]string{"Authorization": "Bearer " + tok, "Origin": "https://evil.example"}, http.StatusForbidden},
		{"foreign origin on healthz", "GET", "/healthz", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"allowed origin", "GET", "/v1/models", map[string]string{"Authorization": "Bearer " + tok, "Origin": "https://discord.com"}, http.StatusTeapot},
		{"allowed origin without token", "GET", "/v1/models", map[string]string{"Origin": "https://ptb.discord.com"}, http.StatusUnauthorized},
		{"preflight", "OPTIONS", "/v1/chat/completions", map[string]string{"Origin": "https://canary.discord.com", "Access-Control-Request-Method": "POST"}, http.StatusNoContent},
		{"foreign preflight", "OPTIONS", "/v1/chat/completions", map[string]string{"Origin": "http://localhost:3000", "Access-Control-Request-Method": "POST"}, http.StatusForbidden},
	}
	for _, c := range cases {
		w := do(c.method, c.target, c.hdr)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
		if o := c.hdr["Origin"]; o != "" && w.Code != http.StatusForbidden {
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != o {
				t.Errorf("%s: Access-Control-Allow-Origin %q, want %q", c.name, got, o)
			}
		}
	}
	w := do("OPTIONS", "/v1/chat/completions", map[string]string{"Origin": "https://discord.com", "Access-Control-Request-Method": "POST"})
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != "Authorization, Content-Type, X-Api-Key, X-Vox-Protocol, X-Vox-Tenant" {
		t.Errorf("preflight Allow-Headers %q", got)
	}
	// Anthropic / OpenAI 的 JS SDK 预检时要带的头原样放行（来源已过白名单，真正的请求还要验令牌）。
	sdk := "anthropic-version, content-type, x-api-key, x-stainless-lang, x-stainless-retry-count"
	w = do("OPTIONS", "/v1/messages", map[string]string{"Origin": "https://discord.com", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": sdk})
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != sdk {
		t.Errorf("SDK preflight Allow-Headers %q, want %q", got, sdk)
	}
	// 不在白名单的来源照样拒绝，不会因为要求的头而放行。
	w = do("OPTIONS", "/v1/messages", map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": sdk})
	if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Headers") != "" {
		t.Errorf("foreign SDK preflight: status %d, Allow-Headers %q", w.Code, w.Header().Get("Access-Control-Allow-Headers"))
	}
}

// 本机网关自己发的页面（本机字幕页）：Origin = http://<Host>，且 Host 是字面回环地址才放行；令牌照样要。
func TestGuardLoopbackSameOrigin(t *testing.T) {
	const tok = "secret-token"
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := Guard(ok, GuardConfig{Token: tok, Origins: DefaultOrigins})
	cases := []struct {
		host, origin string
		want         int
	}{
		{"127.0.0.1:8080", "http://127.0.0.1:8080", http.StatusTeapot},
		{"localhost:8080", "http://localhost:8080", http.StatusTeapot},
		{"[::1]:8080", "http://[::1]:8080", http.StatusTeapot},
		{"127.0.0.1:8080", "http://127.0.0.1:9999", http.StatusForbidden},       // 别的本机端口上的网页
		{"evil.example:8080", "http://evil.example:8080", http.StatusForbidden}, // DNS 重绑定
		{"127.0.0.1:8080", "https://127.0.0.1:8080", http.StatusForbidden},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/v1/plugin/captions?token="+tok, nil)
		r.Host = c.host
		r.Header.Set("Origin", c.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("host %s origin %s: status %d, want %d", c.host, c.origin, w.Code, c.want)
		}
	}
}
