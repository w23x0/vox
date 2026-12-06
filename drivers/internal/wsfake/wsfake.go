// Package wsfake 是 driver 测试用的假上游 WebSocket 服务器，和读取官方 SDK 录音（drivers/testdata/sdk_capture.py
// 产出的 testdata/sdk_*.json）的工具。只给测试用。
//
// 我们没有 OpenAI / Google 的密钥，driver 的对照验证是：让 driver 连这个假服务器，录下它发出的握手和消息，
// 和官方 SDK 连同样假服务器时录下的逐项比；服务端事件用官方文档 / SDK 测试里的样例回放。
package wsfake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
)

// Server 是一个只接一条连接的假上游。
type Server struct {
	URL string // http://127.0.0.1:port，driver 的 endpoint 用它

	mu        sync.Mutex
	path      string // 含查询串
	header    http.Header
	messages  []json.RawMessage
	connected chan struct{}
	done      chan struct{}
}

// Reply 根据收到的客户端消息决定回什么（每条是一个完整的 JSON 文本帧）。
type Reply func(msg map[string]any) []string

// New 起一个假服务器：连上先发 greeting，之后每收到一条消息就按 reply 回。
// closeAfter 非 nil 且对某条消息返回 true 时，回完就以 1000 关闭连接。
func New(t *testing.T, greeting []string, reply Reply, closeAfter func(map[string]any) bool) *Server {
	t.Helper()
	return NewClosing(t, greeting, reply, closeAfter, websocket.StatusNormalClosure, "")
}

// NewClosing 同 New，但 closeAfter 触发时用给定的关闭码和原因关闭（模拟上游带错误说明断开）。
func NewClosing(t *testing.T, greeting []string, reply Reply, closeAfter func(map[string]any) bool, code websocket.StatusCode, reason string) *Server {
	t.Helper()
	s := &Server{connected: make(chan struct{}), done: make(chan struct{})}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.path, s.header = r.URL.RequestURI(), r.Header.Clone()
		s.mu.Unlock()
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer close(s.done)
		defer conn.CloseNow()
		conn.SetReadLimit(8 << 20)
		close(s.connected)
		ctx := r.Context()
		for _, g := range greeting {
			if conn.Write(ctx, websocket.MessageText, []byte(g)) != nil {
				return
			}
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			s.mu.Lock()
			s.messages = append(s.messages, append(json.RawMessage(nil), data...))
			s.mu.Unlock()
			if reply != nil {
				for _, ev := range reply(msg) {
					if conn.Write(ctx, websocket.MessageText, []byte(ev)) != nil {
						return
					}
				}
			}
			if closeAfter != nil && closeAfter(msg) {
				conn.Close(code, reason)
				return
			}
		}
	}))
	t.Cleanup(hs.Close)
	s.URL = hs.URL
	return s
}

// Path 返回握手请求的路径和查询串。
func (s *Server) Path() string { s.mu.Lock(); defer s.mu.Unlock(); return s.path }

// Header 返回握手请求头。
func (s *Server) Header() http.Header { s.mu.Lock(); defer s.mu.Unlock(); return s.header }

// Messages 返回到目前为止收到的客户端消息。
func (s *Server) Messages() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]json.RawMessage(nil), s.messages...)
}

// Wait 等连接结束（driver 关掉连接或服务端主动关闭）。
func (s *Server) Wait(ctx context.Context) {
	select {
	case <-s.done:
	case <-ctx.Done():
	}
}

// Capture 是 sdk_capture.py 录下的一次官方 SDK 会话。
type Capture struct {
	SDK       string `json:"sdk"`
	Note      string `json:"note"`
	Handshake struct {
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
	} `json:"handshake"`
	Messages []json.RawMessage `json:"messages"`
}

// Load 读一份录音。
func Load(t *testing.T, path string) Capture {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c Capture
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// Generic 把 JSON 解成 any，便于 reflect.DeepEqual 比较（不受键顺序、空白影响）。
func Generic(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("bad JSON %s: %v", raw, err)
	}
	return v
}

// CamelKeys 把对象键里的 snake_case 统一成 lowerCamelCase。
//
// 用于 Gemini：google-genai 发的消息键是混写的（顶层 realtime_input / client_content、speechConfig 里的
// voice_config……），官方 WebSocket 文档的例子则一律 lowerCamelCase。两种写法 protobuf JSON 解析都认
// （proto3 JSON 映射规定解析方必须同时接受原字段名和 lowerCamelCase 名），所以比对前统一。
func CamelKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[camel(k)] = CamelKeys(val)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = CamelKeys(val)
		}
		return out
	}
	return v
}

func camel(s string) string {
	if !strings.Contains(s, "_") {
		return s
	}
	var b strings.Builder
	up := false
	for _, r := range s {
		if r == '_' {
			up = true
			continue
		}
		if up {
			r = unicode.ToUpper(r)
			up = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// TelemetryHeaders 是 SDK 每个请求都带、和协议无关的头，对照时不比：
// WebSocket 握手本身的头、SDK 的遥测头（User-Agent、X-Stainless-*、x-goog-api-client）、
// 以及 HTTP 客户端的通用默认头（Accept / Content-Type：WebSocket 升级请求没有请求体，服务端不看）。
func TelemetryHeaders(name string) bool {
	switch name {
	case "host", "upgrade", "connection", "sec-websocket-key", "sec-websocket-version", "sec-websocket-extensions",
		"user-agent", "accept", "content-type", "x-goog-api-client":
		return true
	}
	return strings.HasPrefix(name, "x-stainless-")
}

// Sink 记录 driver 的输出帧，测试里当 contract.Call.Out 用。
type Sink struct {
	mu     sync.Mutex
	frames []contract.Frame
	notify chan struct{}
}

// NewSink 建一个空 Sink。
func NewSink() *Sink { return &Sink{notify: make(chan struct{}, 4096)} }

// Put 实现 contract.Sink。
func (s *Sink) Put(_ context.Context, f contract.Frame) error {
	s.mu.Lock()
	s.frames = append(s.frames, f)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

// All 返回到目前为止的全部输出帧。
func (s *Sink) All() []contract.Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.Frame(nil), s.frames...)
}

// Captions 返回输出里的字幕快照。
func (s *Sink) Captions() []contract.Caption {
	var cs []contract.Caption
	for _, f := range s.All() {
		if f.Codec == contract.CodecCaption {
			var c contract.Caption
			_ = json.Unmarshal(f.Data, &c)
			cs = append(cs, c)
		}
	}
	return cs
}

// WaitFor 等到输出里出现满足 ok 的帧，最多 5 秒。
// TurnEnds 返回到目前为止收到的 turn_end 控制帧（按顺序）。
func (s *Sink) TurnEnds() []contract.TurnEnd {
	var out []contract.TurnEnd
	for _, f := range s.All() {
		if t, ok := contract.ParseTurnEnd(f); ok {
			out = append(out, t)
		}
	}
	return out
}

func (s *Sink) WaitFor(t *testing.T, ok func(contract.Frame) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		for _, f := range s.All() {
			if ok(f) {
				return
			}
		}
		select {
		case <-s.notify:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatal("timed out waiting for output frame")
		}
	}
}
