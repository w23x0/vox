package main

// 插件这一侧：一个假的外壳（照插件接口协议回话）。真正的配对逻辑在 app/pairing 测，外壳那一侧的端点在 app/pluginapi 测。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeShell struct {
	holds atomic.Int32
	last  atomic.Value // 最近一次转过来的请求："METHOD path token body"
}

func (f *fakeShell) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/plugin/pairing/hold" {
		if r.URL.Query().Get("token") != "tok" {
			http.Error(w, "no", 401)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		f.holds.Add(1)
		defer f.holds.Add(-1)
		ctx := c.CloseRead(context.Background())
		<-ctx.Done()
		return
	}
	b, _ := io.ReadAll(r.Body)
	f.last.Store(r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(b))
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"code":"vox-pair1:x","friends":[]}`))
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 插件在跑时一直持有节点入口，停了（ctx 结束）就放手；外壳断开后会重连。
func TestHold(t *testing.T) {
	shell := &fakeShell{}
	srv := httptest.NewServer(shell)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { hold(ctx, srv.URL, "tok"); close(done) }()
	waitFor(t, func() bool { return shell.holds.Load() == 1 })
	srv.CloseClientConnections() // 外壳那边断了：插件重连
	waitFor(t, func() bool { return shell.holds.Load() == 1 })
	cancel()
	<-done
	waitFor(t, func() bool { return shell.holds.Load() == 0 })
}

// 设置页：页面本身谁都能看（里面没有秘密），/api/… 要带 key 才转给外壳，转的时候换成本机令牌；只认外壳给的地址。
func TestPageProxy(t *testing.T) {
	shell := &fakeShell{}
	srv := httptest.NewServer(shell)
	defer srv.Close()
	page := httptest.NewUnstartedServer(nil)
	addr := page.Listener.Addr().String()
	page.Config.Handler = handler(srv.URL, "tok", addr, "k123")
	page.Start()
	defer page.Close()

	do := func(method, path, auth, body string, host string) (int, string) {
		req, _ := http.NewRequest(method, page.URL+path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := do("GET", "/", "", "", ""); code != 200 || !strings.Contains(body, "<title>配对</title>") {
		t.Fatalf("page %d", code)
	}
	if code, _ := do("GET", "/api/", "", "", ""); code != 403 {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := do("GET", "/api/", "wrong", "", ""); code != 403 {
		t.Fatalf("wrong key: %d", code)
	}
	if code, _ := do("GET", "/", "", "", "evil.example:80"); code != http.StatusMisdirectedRequest {
		t.Fatalf("rebinding: %d", code)
	}
	if code, body := do("GET", "/api/", "k123", "", ""); code != 200 || !strings.Contains(body, "vox-pair1:x") {
		t.Fatalf("status %d %s", code, body)
	}
	if got := shell.last.Load().(string); got != "GET /v1/plugin/pairing Bearer tok " {
		t.Fatalf("forwarded %q", got)
	}
	if code, _ := do("POST", "/api/friends/ID1/talk", "k123", `{}`, ""); code != 200 {
		t.Fatalf("talk %d", code)
	}
	if got := shell.last.Load().(string); got != "POST /v1/plugin/pairing/friends/ID1/talk Bearer tok {}" {
		t.Fatalf("forwarded %q", got)
	}
}
