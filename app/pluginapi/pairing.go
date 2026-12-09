package pluginapi

// 熟人配对的端点（0.1 experimental）：配对插件经它们向外壳要能力，和要模型调用一样。
// 机器身份、凭证、连接都在外壳里（app/pairing），这些端点只收发配对码、名单和开关，不给出任何凭证或密钥。
//
//	GET    /v1/plugin/pairing                       状态：本机配对码、节点入口、熟人列表
//	GET    /v1/plugin/pairing/hold                  WebSocket：连着期间节点入口开着（插件在跑时一直连着，插件停了入口就关）
//	PUT    /v1/plugin/pairing/config                改端口、公网地址、牵线节点
//	POST   /v1/plugin/pairing/friends               按对方配对码加熟人 {"code":"vox-pair1:…","name":"可选"}
//	PATCH  /v1/plugin/pairing/friends/{id}          改名字和两个允许开关 {"name":…,"allow_token":…,"allow_own":…}
//	DELETE /v1/plugin/pairing/friends/{id}          移出名单（立即断开）
//	POST   /v1/plugin/pairing/friends/{id}/talk     开始对 TA 说话（「让别人听懂我」多一个输出）
//	DELETE /v1/plugin/pairing/friends/{id}/talk     停止对 TA 说话

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/gateway/entry"
)

// Pairing 是外壳给熟人配对的能力（app 里由 app/pairing 和流水线实现）。
type Pairing interface {
	Status() pairing.Status
	Hold() (release func())
	Add(code, name string) (pairing.Friend, error)
	Remove(id string) error
	Update(id string, p pairing.Patch) error
	Configure(c pairing.Config) error
	StartTalk(id string) error
	StopTalk(id string) error
}

func (a *api) pairingRoutes(h func(http.HandlerFunc) http.Handler) []entry.Route {
	p := a.Pairing
	if p == nil {
		return nil
	}
	status := func(w http.ResponseWriter) { writeJSON(w, http.StatusOK, p.Status()) }
	// do 执行一个操作，成功回最新状态，失败回 400 和原因（给人看的中文）。
	do := func(w http.ResponseWriter, err error) {
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		status(w)
	}
	body := func(w http.ResponseWriter, r *http.Request, v any) bool {
		b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err == nil {
			err = strictJSON(b, v)
		}
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return false
		}
		return true
	}
	return []entry.Route{
		{Method: "GET", Path: "/v1/plugin/pairing", Handler: h(func(w http.ResponseWriter, r *http.Request) { status(w) })},
		{Method: "GET", Path: "/v1/plugin/pairing/hold", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, a.accept)
			if err != nil {
				return
			}
			release := p.Hold()
			defer release()
			// 不收任何消息：连着就算持有，断了（插件停了、崩了）就放手。
			ctx := ws.CloseRead(context.Background())
			select {
			case <-ctx.Done():
			case <-r.Context().Done():
			}
			ws.Close(websocket.StatusNormalClosure, "")
		})},
		{Method: "PUT", Path: "/v1/plugin/pairing/config", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			var c pairing.Config
			if body(w, r, &c) {
				do(w, p.Configure(c))
			}
		})},
		{Method: "POST", Path: "/v1/plugin/pairing/friends", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Code string `json:"code"`
				Name string `json:"name"`
			}
			if body(w, r, &req) {
				_, err := p.Add(req.Code, strings.TrimSpace(req.Name))
				do(w, err)
			}
		})},
		{Method: "PATCH", Path: "/v1/plugin/pairing/friends/{id}", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			var patch pairing.Patch
			if body(w, r, &patch) {
				do(w, p.Update(r.PathValue("id"), patch))
			}
		})},
		{Method: "DELETE", Path: "/v1/plugin/pairing/friends/{id}", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			do(w, p.Remove(r.PathValue("id")))
		})},
		{Method: "POST", Path: "/v1/plugin/pairing/friends/{id}/talk", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			do(w, p.StartTalk(r.PathValue("id")))
		})},
		{Method: "DELETE", Path: "/v1/plugin/pairing/friends/{id}/talk", Handler: h(func(w http.ResponseWriter, r *http.Request) {
			do(w, p.StopTalk(r.PathValue("id")))
		})},
	}
}
