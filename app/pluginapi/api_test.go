package pluginapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/app/captionbus"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/entry"
)

// 插件接口的回环测试：真的起一个本机网关（和 App 同一套 entry），用 WebSocket / HTTP 客户端连。

const tok = "test-token"

type fixture struct {
	srv    *httptest.Server
	bus    *captionbus.Bus
	inputs *Inputs
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{bus: captionbus.New(), inputs: &Inputs{}}
	page := fstest.MapFS{"index.html": {Data: []byte("<html>captions</html>")}, "assets/a.js": {Data: []byte("x")}}
	h, err := entry.New(entry.Config{
		Engine: engine.New(nil), DefaultTenant: "local", Token: tok,
		Extra: Routes(Config{Bus: f.bus, Inputs: f.inputs, Reserved: []string{"listen", "speak"}, Page: page}),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(h)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) dial(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(f.srv.URL, "http") + path
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	c, _, err := websocket.Dial(ctx, u+sep+"token="+tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func readJSON(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fixture) post(t *testing.T, path, body string, auth bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", f.srv.URL+path, strings.NewReader(body))
	if auth {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestSubscribeAndPush(t *testing.T) {
	f := newFixture(t)
	f.bus.SetDisplay(captionbus.Display{Style: json.RawMessage(`{"version":2}`), Hidden: []string{"speak"}})
	f.bus.Publish(captionfeed.Snapshot{Stream: "speak", ID: "open", Role: "source", Text: "half"})

	c := f.dial(t, "/v1/plugin/captions?name=VRChat&stream=speak")
	if m := readJSON(t, c); m["type"] != "display" || m["hidden"].([]any)[0] != "speak" {
		t.Fatalf("first message %v", m)
	}
	if m := readJSON(t, c); m["type"] != "caption" || m["id"] != "open" {
		t.Fatalf("open sentence %v", m)
	}
	if subs := f.bus.Subscribers(); len(subs) != 1 || subs[0].Name != "VRChat" || subs[0].Streams[0] != "speak" {
		t.Fatalf("subscribers %+v", subs)
	}

	f.bus.Publish(captionfeed.Snapshot{Stream: "listen", ID: "x", Role: "target", Text: "not mine", Final: true})
	f.bus.Publish(captionfeed.Snapshot{Stream: "speak", ID: "y", Role: "target", Text: "hello", Final: true})
	if m := readJSON(t, c); m["id"] != "y" || m["text"] != "hello" || m["final"] != true {
		t.Fatalf("live caption %v", m)
	}

	// 别的插件推带说话人的字幕：订阅全部的人收得到。
	all := f.dial(t, "/v1/plugin/captions")
	readJSON(t, all) // display
	readJSON(t, all) // 还没定稿的 speak/open
	if r := f.post(t, "/v1/plugin/captions", `{"stream":"discord","id":"1","role":"target","text":"hi","final":false,"speaker":"Alice"}`, true); r.StatusCode != 204 {
		t.Fatalf("push status %d", r.StatusCode)
	}
	if m := readJSON(t, all); m["stream"] != "discord" || m["speaker"] != "Alice" {
		t.Fatalf("pushed caption %v", m)
	}
	// WebSocket 上顺手推。
	ctx := context.Background()
	if err := all.Write(ctx, websocket.MessageText, []byte(`{"type":"caption","stream":"discord","id":"1","role":"target","text":"hi there","final":true,"speaker":"Alice"}`)); err != nil {
		t.Fatal(err)
	}
	if m := readJSON(t, all); m["text"] != "hi there" {
		t.Fatalf("ws pushed caption %v", m)
	}
}

func TestPushRejects(t *testing.T) {
	f := newFixture(t)
	cases := map[string]string{
		"reserved stream": `{"stream":"listen","id":"1","role":"target","text":"x","final":true}`,
		"no id":           `{"stream":"a","role":"target","text":"x","final":true}`,
		"bad role":        `{"stream":"a","id":"1","role":"answer","text":"x","final":true}`,
		"unknown field":   `{"stream":"a","id":"1","role":"target","text":"x","final":true,"color":"red"}`,
		"bad in array":    `[{"stream":"a","id":"1","role":"target","text":"x"},{"stream":"speak","id":"2","role":"target","text":"y"}]`,
	}
	sub := f.bus.Subscribe("", nil, 0)
	defer sub.Close()
	<-sub.C() // display
	for name, body := range cases {
		if r := f.post(t, "/v1/plugin/captions", body, true); r.StatusCode != 400 {
			t.Errorf("%s: status %d", name, r.StatusCode)
		}
	}
	select {
	case m := <-sub.C():
		t.Fatalf("rejected push leaked onto the bus: %+v", m.Caption)
	default:
	}
	if r := f.post(t, "/v1/plugin/captions", `{"stream":"a","id":"1","role":"target","text":"x"}`, false); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	// 订阅连接上推了不认识的消息：断开并说明原因。
	c := f.dial(t, "/v1/plugin/captions")
	readJSON(t, c)
	c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"hello"}`))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusUnsupportedData {
		t.Fatalf("want unsupported-data close, got %v", err)
	}
}

func TestInfoAndPage(t *testing.T) {
	f := newFixture(t)
	req, _ := http.NewRequest("GET", f.srv.URL+"/v1/plugin", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info Info
	json.NewDecoder(resp.Body).Decode(&info)
	resp.Body.Close()
	if info.Protocol != "0.1" || info.Stability != "experimental" || resp.Header.Get(Header) != "0.1" || len(info.Reserved) != 2 {
		t.Fatalf("info %+v header %q", info, resp.Header.Get(Header))
	}
	// 字幕页的静态文件不要令牌。
	for _, p := range []string{"/captions", "/assets/a.js"} {
		resp, err := http.Get(f.srv.URL + p)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", p, resp.StatusCode, err)
		}
		resp.Body.Close()
	}
}

func TestInput(t *testing.T) {
	f := newFixture(t)
	changes := make(chan struct{}, 10)
	f.inputs.OnChange(func() { changes <- struct{}{} })
	if _, err := f.inputs.Open("game", 16000, func([]byte) {}); err == nil {
		t.Fatal("opened an input nobody provides")
	}
	c := f.dial(t, "/v1/plugin/input?name=game")
	<-changes
	if n := f.inputs.Names(); len(n) != 1 || n[0] != "game" {
		t.Fatalf("names %v", n)
	}

	got := make(chan []byte, 10)
	src, err := f.inputs.Open("game", 16000, func(b []byte) { got <- b })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.inputs.Open("game", 16000, func([]byte) {}); err != ErrInputBusy {
		t.Fatalf("second user: %v", err)
	}
	if m := readJSON(t, c); m["type"] != "start" || m["rate"] != float64(16000) || m["codec"] != "pcm16" {
		t.Fatalf("start %v", m)
	}
	c.Write(context.Background(), websocket.MessageBinary, []byte{1, 2, 3, 4})
	select {
	case b := <-got:
		if len(b) != 4 {
			t.Fatalf("pcm %v", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no pcm")
	}

	// 插件断开：流水线收到健康变化，Health 报错；重连回来再收到 start。
	kicked := make(chan struct{}, 10)
	src.OnHealth(func() { kicked <- struct{}{} })
	c.Close(websocket.StatusNormalClosure, "")
	<-kicked
	if src.Health() == nil {
		t.Fatal("health ok after disconnect")
	}
	c2 := f.dial(t, "/v1/plugin/input?name=game")
	<-kicked
	if src.Health() != nil {
		t.Fatal("health bad after reconnect")
	}
	if m := readJSON(t, c2); m["type"] != "start" {
		t.Fatalf("restart %v", m)
	}
	src.Close()
	if m := readJSON(t, c2); m["type"] != "stop" {
		t.Fatalf("stop %v", m)
	}
	// 同名第二个连接被拒。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/v1/plugin/input?name=game&token=" + tok
	if _, resp, err := websocket.Dial(ctx, u, nil); err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate name accepted: %v", err)
	}
}
