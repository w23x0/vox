package dashscope

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

// 自定义地址：别的主机保留路径前缀（挂在路径前缀下的反代），阿里云自己的地址和 auto 照旧只取协议和主机。
func TestEndpointRoot(t *testing.T) {
	cases := map[string]string{
		"https://dashscope.aliyuncs.com":                    "https://dashscope.aliyuncs.com",
		"https://dashscope.aliyuncs.com/compatible-mode/v1": "https://dashscope.aliyuncs.com",
		"https://dashscope-intl.aliyuncs.com/":              "https://dashscope-intl.aliyuncs.com",
		"https://proxy.example.com/dashscope/":              "https://proxy.example.com/dashscope",
		"http://127.0.0.1:8080/a/b":                         "http://127.0.0.1:8080/a/b",
		"https://proxy.example.com":                         "https://proxy.example.com",
		"auto":                                              defaultEndpoint,
	}
	for in, want := range cases {
		m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"qwen-flash","endpoint":%q,"api_key":"k"}`, in)))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := m.(*chatModel).cfg.Endpoint; got != want {
			t.Errorf("%s: endpoint = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"ftp://x", "https://x/p?q=1", "https://x/p#f", "x"} {
		if _, err := (Driver{}).Open(json.RawMessage(fmt.Sprintf(`{"endpoint":%q,"api_key":"k"}`, bad))); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestChatUnderPathPrefix(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	m, err := Driver{}.Open(json.RawMessage(fmt.Sprintf(`{"model":"qwen-flash","endpoint":%q,"api_key":"k"}`, srv.URL+"/proxy/ds/")))
	if err != nil {
		t.Fatal(err)
	}
	err = m.Run(context.Background(), contract.Call{Mode: contract.Unary, In: feed(contract.Text("hi")), Out: wsfake.NewSink(), Report: func(contract.Usage) {}})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/proxy/ds/compatible-mode/v1/chat/completions" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestLiveTranslateURLUnderPathPrefix(t *testing.T) {
	m, err := Driver{}.Open(json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"https://proxy.example.com/ds","api_key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	lm := m.(*liveModel)
	if got := lm.wsURL(lm.cfg.Endpoint); got != "wss://proxy.example.com/ds/api-ws/v1/realtime?model=qwen3.8-livetranslate-flash-realtime" {
		t.Errorf("ws url = %q", got)
	}
}
