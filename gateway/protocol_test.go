package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompatibleProtocol(t *testing.T) {
	for v, want := range map[string]bool{
		ProtocolVersion: true,
		"0.1.7":         true, // 修订号不影响
		"v0.1":          true,
		"0.2":           false, // 0.x 次版本变了就不兼容
		"1.1":           false,
		"0":             false,
		"":              false,
		"abc":           false,
	} {
		if got := CompatibleProtocol(v); got != want {
			t.Errorf("CompatibleProtocol(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWithProtocol(t *testing.T) {
	h := WithProtocol(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	cases := []struct {
		name   string
		header string
		query  string
		status int
	}{
		{"no declaration", "", "", http.StatusTeapot},
		{"header ok", ProtocolVersion, "", http.StatusTeapot},
		{"query ok", "", ProtocolVersion, http.StatusTeapot},
		{"header mismatch", "0.9", "", http.StatusBadRequest},
		{"query mismatch", "", "2.0", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			url := "/v1/ws"
			if c.query != "" {
				url += "?" + ProtocolQuery + "=" + c.query
			}
			r := httptest.NewRequest("GET", url, nil)
			if c.header != "" {
				r.Header.Set(ProtocolHeader, c.header)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != c.status {
				t.Fatalf("status = %d, want %d", w.Code, c.status)
			}
			if got := w.Header().Get(ProtocolHeader); got != ProtocolVersion {
				t.Fatalf("%s = %q", ProtocolHeader, got)
			}
			if c.status == http.StatusBadRequest {
				var body struct {
					Error    string       `json:"error"`
					Protocol ProtocolInfo `json:"protocol"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error == "" || body.Protocol != Protocol() {
					t.Fatalf("body = %s (%v)", w.Body, err)
				}
			}
		})
	}
}
