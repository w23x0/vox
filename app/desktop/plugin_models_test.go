package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway"
)

// modelPlugin 冒充一个插件进程：直接交消息给宿主，从管道读宿主写来的行。
type modelPlugin struct {
	t    *testing.T
	h    *pluginHost
	r    *process
	in   *bufio.Scanner
	call uint64
}

func newModelPlugin(t *testing.T, h *pluginHost) *modelPlugin {
	ctx, cancel := context.WithCancel(h.ctx)
	r := &process{ctx: ctx, cancel: cancel, ready: true, out: make(chan delivery, 128),
		p: &installed{manifest: plugin.Manifest{ID: "test.model"}}}
	r.p.run = r
	pr, pw := io.Pipe()
	h.workers.Go(func() { h.write(r, pw) })
	t.Cleanup(func() { cancel(); pr.Close() })
	sc := bufio.NewScanner(pr)
	sc.Buffer(nil, plugin.MaxLine)
	return &modelPlugin{t: t, h: h, r: r, in: sc}
}

func (p *modelPlugin) send(method, id string, value any) uint64 {
	p.t.Helper()
	p.call++
	raw, _ := json.Marshal(value)
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	if err := p.h.receive(p.r, plugin.Message{Op: "call", Call: p.call, Method: method, ID: id, Value: raw}); err != nil {
		p.t.Fatal(err)
	}
	return p.call
}

func (p *modelPlugin) next() plugin.Message {
	p.t.Helper()
	if !p.in.Scan() {
		p.t.Fatal("宿主断开了插件", p.r.p.problem)
	}
	var m plugin.Message
	if err := plugin.Decode(p.in.Bytes(), &m); err != nil {
		p.t.Fatal(err)
	}
	return m
}

// result 等一次调用的结果，期间不该有别的消息。
func (p *modelPlugin) result(call uint64) plugin.Message {
	p.t.Helper()
	m := p.next()
	if m.Op != "result" || m.Call != call {
		p.t.Fatalf("应收到 %d 的结果：%+v", call, m)
	}
	return m
}

// chatServer 是本地假的 OpenAI 兼容接口。
func chatServer(t *testing.T, reply http.HandlerFunc) string {
	srv := httptest.NewServer(reply)
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func addChannel(h *harness, name, endpoint, model string) {
	res := h.call("saveChannel", map[string]any{"channel": map[string]any{"name": name, "driver": "openai", "endpoint": endpoint,
		"models": []map[string]string{{"id": model, "api": "chat"}}}})
	h.call("setKey", map[string]string{"id": res.(map[string]any)["id"].(string), "key": "sk-" + name})
}

// 插件只写模型名就能用文本模型；输出比发送队列长得多也不会被当成卡死断开。
func TestPluginCallsTextModelByName(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	const n = 600
	endpoint := chatServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-first" {
			t.Errorf("应使用排在前面的渠道：%q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for range n {
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"字"}}]}`+"\n\n")
		}
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	})
	addChannel(h, "first", endpoint, "my-chat")
	addChannel(h, "second", endpoint, "my-chat")

	p := newModelPlugin(t, h.core.plugins)
	list := p.result(p.send("model.list", "", nil))
	if s := string(list.Value); strings.Count(s, `"my-chat"`) != 1 || strings.Contains(s, "sk-first") || strings.Contains(s, `"first`) {
		t.Fatalf("模型列表应不重名、不带渠道和密钥：%s", s)
	}
	open := p.result(p.send("model.open", "a", map[string]any{"model": "my-chat", "mode": "stream"}))
	if open.Error != "" {
		t.Fatal(open.Error)
	}
	p.send("model.send", "a", gateway.JSONFrame{Kind: "text", Text: "你好"})
	p.send("model.end", "a", nil)
	var text strings.Builder
	for {
		m := p.next()
		if m.Op == "result" {
			if m.Error != "" {
				t.Fatal(m.Error)
			}
			continue
		}
		if m.ID != "a" {
			t.Fatalf("输出没带调用编号：%+v", m)
		}
		if m.Op == "modelEnd" {
			if m.Error != "" {
				t.Fatal(m.Error)
			}
			break
		}
		var f gateway.JSONFrame
		if err := json.Unmarshal(m.Value, &f); err != nil {
			t.Fatal(err)
		}
		if f.Kind == "text" {
			text.WriteString(f.Text)
		}
	}
	if text.String() != strings.Repeat("字", n) {
		t.Fatalf("输出不完整：%d 字", len([]rune(text.String())))
	}
	if m := p.result(p.send("model.send", "a", gateway.JSONFrame{Kind: "text", Text: "晚了"})); m.Error == "" {
		t.Fatal("结束后再送应报错")
	}
}

// 用不了的情况都明确报错，服务商的错误带分类。
func TestPluginModelErrors(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	addChannel(h, "bad", chatServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"bad key","code":"invalid_api_key"}}`)
	}), "my-chat")
	p := newModelPlugin(t, h.core.plugins)
	for _, c := range []struct {
		id    string
		value map[string]any
		want  string
	}{
		{"a", map[string]any{"model": "nobody", "mode": "unary"}, "没有渠道配置了它"},
		{"a", map[string]any{"model": "my-chat"}, "mode"},
		{"a", map[string]any{"model": "my-chat", "mode": "unary", "channel": "bad"}, "model.open 需要"},
		{"", map[string]any{"model": "my-chat", "mode": "unary"}, "id"},
		{"a", map[string]any{"model": "my-chat", "mode": "duplex"}, "不支持"},
	} {
		if m := p.result(p.send("model.open", c.id, c.value)); !strings.Contains(m.Error, c.want) {
			t.Errorf("%v：%q", c.value, m.Error)
		}
	}
	if m := p.result(p.send("model.open", "a", map[string]any{"model": "my-chat", "mode": "unary"})); m.Error != "" {
		t.Fatal(m.Error)
	}
	if m := p.result(p.send("model.open", "a", map[string]any{"model": "my-chat", "mode": "unary"})); m.Error == "" {
		t.Fatal("编号重复应报错")
	}
	p.send("model.send", "a", gateway.JSONFrame{Kind: "text", Text: "你好"})
	p.send("model.end", "a", nil)
	for {
		m := p.next()
		if m.Op == "modelEnd" {
			if m.Code != "auth" || !strings.Contains(m.Error, "密钥") {
				t.Fatalf("应报密钥不对：%+v", m)
			}
			break
		}
	}
}

// 插件取消、或者插件停掉，模型调用都要跟着结束。
func TestPluginModelStops(t *testing.T) {
	noPortal(t)
	h := newHarness(t)
	addChannel(h, "slow", chatServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}), "my-chat")
	p := newModelPlugin(t, h.core.plugins)
	start := func(id string) {
		p.result(p.send("model.open", id, map[string]any{"model": "my-chat", "mode": "unary"}))
		p.result(p.send("model.send", id, gateway.JSONFrame{Kind: "text", Text: "你好"}))
		p.result(p.send("model.end", id, nil))
	}
	start("a")
	p.send("model.cancel", "a", nil)
	for m := p.next(); m.Op != "modelEnd"; m = p.next() {
	}
	start("b")
	p.r.cancel()
	for deadline := time.Now().Add(5 * time.Second); len(h.core.tenant.Sessions()) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("插件停了，模型调用还在")
		}
	}
}
