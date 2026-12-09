package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/plugins/vrchat/chatbox"
)

// 插件这一侧的真测：一个照插件接口协议说话的假外壳（WebSocket）推字幕，本机真实 UDP 端口收 OSC 包。
// 外壳那一侧的协议实现测在 app/pluginapi。

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig(`{"host":"","port":9001,"speak":false,"listen":true}`)
	if err != nil || cfg.Host != "127.0.0.1" || cfg.Port != 9001 || cfg.Speak || !cfg.Listen {
		t.Fatalf("%+v %v", cfg, err)
	}
	if cfg, err := loadConfig(""); err != nil || !cfg.Speak || cfg.Port != 9000 {
		t.Fatalf("default %+v %v", cfg, err)
	}
	for _, bad := range []string{`{"port":70000}`, `{"port":9000.5}`, `{"color":"red"}`, `{`} {
		if _, err := loadConfig(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// fakeShell 是假的插件接口：记下每次连接的查询参数，连上后把 script 里的消息依次发出，然后断开。
type fakeShell struct {
	queries chan url.Values
	script  []string
}

func (f *fakeShell) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/plugin/captions" {
		http.NotFound(w, r)
		return
	}
	f.queries <- r.URL.Query()
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	for _, m := range f.script {
		c.Write(r.Context(), websocket.MessageText, []byte(m))
	}
	time.Sleep(100 * time.Millisecond)
	c.Close(websocket.StatusGoingAway, "bye")
}

func udpSink(t *testing.T) (*net.UDPConn, int) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, c.LocalAddr().(*net.UDPAddr).Port
}

// chatInputs 收包直到安静 quiet 这么久，挑出 /chatbox/input 的文本。
func chatInputs(c *net.UDPConn, quiet time.Duration) []string {
	prefix := []byte("/chatbox/input\x00\x00,sTF\x00\x00\x00\x00")
	var out []string
	buf := make([]byte, 65536)
	for {
		c.SetReadDeadline(time.Now().Add(quiet))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			return out
		}
		if rest, ok := bytes.CutPrefix(buf[:n], prefix); ok {
			out = append(out, string(rest[:bytes.IndexByte(rest, 0)]))
		}
	}
}

func TestRunForwardsCaptionsAndReconnects(t *testing.T) {
	sink, port := udpSink(t)
	shell := &fakeShell{queries: make(chan url.Values, 10), script: []string{
		`{"type":"display","style":{"version":2},"hidden":["speak"]}`,
		`{"type":"caption","t":10,"stream":"speak","id":"a","role":"source","text":"你好","final":true}`,
		`{"type":"caption","t":20,"stream":"speak","id":"b","role":"target","ref":"a","text":"Hel","final":false}`,
		`{"type":"caption","t":30,"stream":"speak","id":"b","role":"target","text":"Hello","final":true,"speaker":"me"}`,
	}}
	srv := httptest.NewServer(shell)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := chatbox.Config{Host: "127.0.0.1", Port: port, Speak: true}
	go func() {
		done <- run(ctx, cfg, srv.URL, "tok", chatbox.Timing{MinInterval: 50 * time.Millisecond, TypingIdle: 50 * time.Millisecond, MaxBacklog: 10})
	}()

	q := <-shell.queries
	if q.Get("token") != "tok" || q.Get("name") != Name || !slices.Equal(q["stream"], []string{"speak"}) {
		t.Fatalf("query %v", q)
	}
	if got := chatInputs(sink, 300*time.Millisecond); len(got) != 1 || got[0] != "Hello" {
		t.Fatalf("first connection sent %q", got)
	}
	// 假外壳发完就断开：插件 1 秒后重连，同一句话再来一遍照样发（去重靠外壳不补发已定稿的句子）。
	select {
	case <-shell.queries:
	case <-time.After(3 * time.Second):
		t.Fatal("did not reconnect")
	}
	if got := chatInputs(sink, 300*time.Millisecond); len(got) != 1 {
		t.Fatalf("second connection sent %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunNoStreamsIdles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// 两路都没勾：不连外壳（地址是假的也没关系），等到被停。
	if err := run(ctx, chatbox.Config{Host: "127.0.0.1", Port: 9000}, "http://127.0.0.1:1", "tok", chatbox.DefaultTiming); err != nil {
		t.Fatal(err)
	}
}

func TestSubscribeURL(t *testing.T) {
	u, err := subscribeURL("http://127.0.0.1:8080", "a b", []string{"speak", "listen"})
	if err != nil || u != "ws://127.0.0.1:8080/v1/plugin/captions?name=VRChat+%E8%81%8A%E5%A4%A9%E6%A1%86&stream=speak&stream=listen&token=a+b" {
		t.Fatalf("%s %v", u, err)
	}
	if _, err := subscribeURL("ftp://x", "t", nil); err == nil {
		t.Fatal("ftp accepted")
	}
}
