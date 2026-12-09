// Package pluginapi 是桌面外壳的本机插件接口（协议 0.1，试验，不承诺稳定），挂在本机网关上、沿用本机令牌。
//
// 插件和外壳之间就是信息流：
//
//	GET  /v1/plugin                信息：协议版本、外壳自己的路、连着的插件输入
//	GET  /v1/plugin/captions       WebSocket：订阅字幕和显示设置（?stream= 可重复，只收这几路；?name= 给用户看的名字），也能顺着推字幕
//	POST /v1/plugin/captions       推字幕（一条快照或一个数组），比如把语音频道里谁在说的字幕推到悬浮窗
//	GET  /v1/plugin/input          WebSocket：当流水线的声音输入（?name= 必填）
//	GET  /captions                 本机字幕页（给 OBS 浏览器源这类寄生插件用，令牌放在 # 后面）
//	…    /v1/plugin/pairing/…      熟人配对插件向外壳要的能力（见 pairing.go）
//
// 字幕格式就是 captionfeed v1 的快照（多一个可选的 speaker）。调模型（文字、声音）直接用兼容接口（/v1/chat/completions 等），
// 这里不另造一套。文档：docs/dev/plugins.md。
package pluginapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/app/captionbus"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/entry"
)

// Version 是插件接口的协议版本。
const (
	Version   = "0.1"
	Stability = "experimental"
	// Header 是每个响应都带的协议版本头。
	Header = "X-Vox-Plugin-Protocol"
)

// Config 配置插件接口。
type Config struct {
	Bus    *captionbus.Bus
	Inputs *Inputs
	// Reserved 是外壳自己的路（流水线的 listen / speak）：插件只能订阅，不能往里推。
	Reserved []string
	// Origins 是放行的浏览器 Origin（和网关的白名单一致）；同源总是放行。
	Origins []string
	// Page 是本机字幕页的静态文件（index.html + assets/），nil = 不提供 /captions。
	Page fs.FS
	// Pairing 是熟人配对的能力，nil = 不提供 /v1/plugin/pairing/…。
	Pairing Pairing
}

type api struct {
	Config
	accept *websocket.AcceptOptions
}

// Routes 返回要挂到本机网关上的路由（entry.Config.Extra）。
func Routes(c Config) []entry.Route {
	pats := make([]string, len(c.Origins))
	for i, o := range c.Origins {
		pats[i] = gateway.NormalizeOrigin(o)
	}
	a := &api{Config: c, accept: &websocket.AcceptOptions{OriginPatterns: pats}}
	h := func(f http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(Header, Version)
			f(w, r)
		})
	}
	routes := []entry.Route{
		{Method: "GET", Path: "/v1/plugin", Handler: h(a.info)},
		{Method: "GET", Path: "/v1/plugin/captions", Handler: h(a.subscribe)},
		{Method: "POST", Path: "/v1/plugin/captions", Handler: h(a.push)},
		{Method: "GET", Path: "/v1/plugin/input", Handler: h(func(w http.ResponseWriter, r *http.Request) { c.Inputs.serve(w, r, a.accept) })},
	}
	routes = append(routes, a.pairingRoutes(h)...)
	if c.Page != nil {
		files := http.FileServerFS(c.Page)
		routes = append(routes,
			entry.Route{Method: "GET", Path: "/captions", Public: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeFileFS(w, r, c.Page, "index.html")
			})},
			entry.Route{Method: "GET", Path: "/assets/", Public: true, Handler: files},
		)
	}
	return routes
}

// Info 是 GET /v1/plugin 的回应。
type Info struct {
	Protocol  string   `json:"protocol"`
	Stability string   `json:"stability"`
	Reserved  []string `json:"reserved"` // 外壳自己的路：只能订阅，不能推
	Inputs    []string `json:"inputs"`   // 连着的插件输入
}

func (a *api) info(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Info{Protocol: Version, Stability: Stability, Reserved: nonNil(a.Reserved), Inputs: nonNil(a.Inputs.Names())})
}

// Caption 是插件推来的一条快照：captionfeed.Snapshot 的字段，t 可带可不带（以外壳收到的时刻为准）。
type Caption struct {
	Type string `json:"type,omitempty"` // WebSocket 上必须是 "caption"；POST 里可省
	captionfeed.Snapshot
}

// check 校验插件推来的快照。
func (a *api) check(c Caption) error {
	s := c.Snapshot
	switch {
	case s.Stream == "":
		return errors.New("caption: stream is required")
	case slices.Contains(a.Reserved, s.Stream):
		return fmt.Errorf("caption: stream %q belongs to the shell's pipeline; pick another name", s.Stream)
	case s.ID == "":
		return errors.New("caption: id is required")
	case s.Role != "source" && s.Role != "target":
		return fmt.Errorf("caption: role must be source or target, got %q", s.Role)
	}
	return nil
}

// decodeCaptions 解析 POST 的 body：一条快照，或快照数组。不认识的字段报错。
func decodeCaptions(b []byte) ([]Caption, error) {
	b = bytes.TrimSpace(b)
	var out []Caption
	if len(b) > 0 && b[0] == '[' {
		if err := strictJSON(b, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var one Caption
	if err := strictJSON(b, &one); err != nil {
		return nil, err
	}
	return []Caption{one}, nil
}

func (a *api) push(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(b) > 1<<20 {
		jsonError(w, http.StatusRequestEntityTooLarge, "body too large (1 MiB max)")
		return
	}
	cs, err := decodeCaptions(b)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, c := range cs { // 先全部校验，要么全收要么全不收
		if c.Type != "" && c.Type != "caption" {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("caption: unknown type %q", c.Type))
			return
		}
		if err := a.check(c); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	for _, c := range cs {
		a.Bus.Publish(c.Snapshot)
	}
	w.WriteHeader(http.StatusNoContent)
}

// 推给订阅者的消息。
type displayMsg struct {
	Type string `json:"type"` // "display"
	captionbus.Display
}

type captionMsg struct {
	Type string `json:"type"` // "caption"
	captionfeed.Snapshot
}

func (a *api) subscribe(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	if name != "" {
		if err := checkName(name); err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	for k := range q {
		if k != "name" && k != "stream" && k != "token" {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("unknown query parameter %q", k))
			return
		}
	}
	ws, err := websocket.Accept(w, r, a.accept)
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	sub := a.Bus.Subscribe(name, q["stream"], 1024)
	defer sub.Close()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	readErr := make(chan error, 1)
	go func() { readErr <- a.readPushes(ctx, ws); cancel() }()

	for {
		var v any
		select {
		case <-ctx.Done():
			err := <-readErr
			if err != nil {
				ws.Close(websocket.StatusUnsupportedData, truncate(err.Error()))
			} else {
				ws.Close(websocket.StatusNormalClosure, "")
			}
			return
		case <-sub.Done():
			ws.Close(websocket.StatusTryAgainLater, "slow consumer")
			return
		case m := <-sub.C():
			if m.Display != nil {
				v = displayMsg{Type: "display", Display: *m.Display}
			} else {
				v = captionMsg{Type: "caption", Snapshot: *m.Caption}
			}
		}
		b, _ := json.Marshal(v)
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		err := ws.Write(wctx, websocket.MessageText, b)
		wcancel()
		if err != nil {
			return
		}
	}
}

// readPushes 收订阅连接上插件顺手推来的字幕（{"type":"caption", …}）。出错返回原因，正常断开返回 nil。
func (a *api) readPushes(ctx context.Context, ws *websocket.Conn) error {
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			return nil
		}
		if typ != websocket.MessageText {
			return errors.New("captions: binary messages are not accepted")
		}
		var c Caption
		if err := strictJSON(b, &c); err != nil {
			return err
		}
		if c.Type != "caption" {
			return fmt.Errorf("captions: unknown message type %q", c.Type)
		}
		if err := a.check(c); err != nil {
			return err
		}
		a.Bus.Publish(c.Snapshot)
	}
}

func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	if d.More() {
		return errors.New("invalid json: trailing data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(v)
	w.Write(append(b, '\n'))
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// truncate 截断 WebSocket 关闭原因（协议限制 123 字节）。
func truncate(s string) string {
	if len(s) <= 120 {
		return s
	}
	s = s[:120]
	for len(s) > 0 && s[len(s)-1]&0xc0 == 0x80 {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0xc0 {
		s = s[:len(s)-1]
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
