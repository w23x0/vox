// Package httpgw 是 HTTP 入口：控制面 + Unary + 流式（SSE）。只做协议适配，逻辑都在 engine。
// 属于自家网关协议（试验性，版本见 gateway.ProtocolVersion），每个响应带 X-Vox-Protocol 头。
//
//	GET    /healthz
//	GET    /v1/protocol  自家协议的版本与稳定级别（gateway.Protocol）
//	GET    /v1/profiles
//	POST   /v1/profiles/{name}/probe  量本机到 name 背后每台机器的往返（记进选路统计），回每个候选的结果
//	GET    /v1/sessions
//	GET    /v1/sessions/{id}   一个会话的信息（选中哪台、带代送时的三段延迟 legs）
//	DELETE /v1/sessions/{id}
//	POST   /v1/unary    {"profile":"echo","input":"hi","params":{...},"thread":"…","deliver":"<字幕流 ID>"}
//	POST   /v1/stream   同上，响应为 text/event-stream
//
// 本机名下的字幕流（「B 直接看 A 的字」，见 captions.go）：
//
//	GET    /v1/captions
//	POST   /v1/captions                               {"id":"可选","plain":false}
//	GET    /v1/captions/{id}
//	DELETE /v1/captions/{id}
//	POST   /v1/captions/{id}/listeners                {"machine":"<听的人的机器 ID>","name":"…","profile":"<路线>","ttl":"720h"}
//	                                                  回邀请（vox listen -invite）；同一个人再 POST 一次拿到按现在的中继生成的新邀请
//	DELETE /v1/captions/{id}/listeners/{machine}      撤销
package httpgw

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
)

// 单次文本调用的整体超时。Duplex 不经过这里。
const callTimeout = 2 * time.Minute

// outBuf 是 HTTP 调用方订阅的缓冲。Reliable 订阅者满了会被踢，所以给足余量；文本帧很小。
const outBuf = 4096

type server struct {
	resolve  gateway.Resolver
	captions *node.Captions
}

// Options 是 HTTP 入口的可选配置。
type Options struct {
	// Captions 是本机名下的字幕流；nil = 这台没有机器身份，/v1/captions 和 deliver 回 503。
	Captions *node.Captions
}

// New 返回 HTTP 入口的 handler。
func New(resolve gateway.Resolver, o Options) http.Handler {
	s := &server{resolve: resolve, captions: o.Captions}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /v1/protocol", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, gateway.Protocol())
	})
	mux.HandleFunc("GET /v1/profiles", s.withTenant(func(w http.ResponseWriter, _ *http.Request, t *engine.Tenant) {
		writeJSON(w, http.StatusOK, t.Profiles())
	}))
	mux.HandleFunc("POST /v1/profiles/{name}/probe", s.withTenant(func(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
		res, err := t.Probe(r.Context(), r.PathValue("name"))
		switch {
		case errors.Is(err, engine.ErrUnknownProfile):
			writeErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, engine.ErrNothingToProbe):
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
		case err != nil:
			writeErr(w, http.StatusInternalServerError, err.Error())
		default:
			writeJSON(w, http.StatusOK, res)
		}
	}))
	mux.HandleFunc("GET /v1/sessions", s.withTenant(func(w http.ResponseWriter, _ *http.Request, t *engine.Tenant) {
		writeJSON(w, http.StatusOK, t.Sessions())
	}))
	mux.HandleFunc("GET /v1/sessions/{id}", s.withTenant(func(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
		sess, ok := t.Session(r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "no such session")
			return
		}
		writeJSON(w, http.StatusOK, sess.Info())
	}))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.withTenant(func(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
		sess, ok := t.Session(r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "no such session")
			return
		}
		sess.Cancel()
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /v1/unary", s.withTenant(s.unary))
	mux.HandleFunc("POST /v1/stream", s.withTenant(s.stream))
	s.captionRoutes(mux)
	return gateway.WithProtocol(mux)
}

func (s *server) withTenant(h func(http.ResponseWriter, *http.Request, *engine.Tenant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := s.resolve(r)
		if err != nil {
			writeErr(w, gateway.HTTPStatus(err), err.Error())
			return
		}
		h(w, r, t)
	}
}

type callReq struct {
	Profile string          `json:"profile"`
	Input   string          `json:"input"`
	Params  json.RawMessage `json:"params,omitempty"`
	Thread  string          `json:"thread,omitempty"` // 续接句柄，见 contract.Call.Thread
	// Deliver 是本机名下一条字幕流的 ID：请调模型的中继把输出直接写进去，听的人在中继上收（见 captions.go）。
	Deliver string `json:"deliver,omitempty"`
}

// open 解析请求、打开会话、订阅、启动并送入输入。
// 会话 ctx 取自 r.Context()：客户端断开 → 请求 ctx 取消 → 会话取消 → 上游请求中止。
func (s *server) open(w http.ResponseWriter, r *http.Request, t *engine.Tenant, mode contract.Mode) (*engine.Session, <-chan contract.Frame, bool) {
	var req callReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return nil, nil, false
	}
	d, err := gateway.DeliveryOf(s.deliverer(), req.Deliver)
	if err != nil {
		writeErr(w, gateway.HTTPStatus(err), err.Error())
		return nil, nil, false
	}
	sess, err := t.Open(r.Context(), engine.OpenOptions{Profile: req.Profile, Mode: mode, Params: req.Params, Thread: req.Thread, Timeout: callTimeout, Deliver: d})
	if err != nil {
		writeErr(w, gateway.HTTPStatus(err), err.Error())
		return nil, nil, false
	}
	sub := sess.Subscribe(queue.Reliable, outBuf)
	sess.Start()
	if err := sess.Send(r.Context(), contract.Text(req.Input)); err != nil {
		sess.Cancel()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, nil, false
	}
	sess.CloseInput()
	return sess, sub.C(), true
}

func (s *server) unary(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
	sess, out, ok := s.open(w, r, t, contract.Unary)
	if !ok {
		return
	}
	var frames []gateway.JSONFrame
	var text strings.Builder
	for f := range out {
		if f.IsControl(contract.CtlError) {
			continue // 错误走下面的 sess.Err()
		}
		if f.Kind == contract.KindText {
			text.Write(f.Data)
		}
		frames = append(frames, gateway.ToJSON(f))
	}
	<-sess.Done()
	if err := sess.Err(); err != nil {
		writeErr(w, gateway.HTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess.ID(), "text": text.String(), "frames": frames, "info": sess.Info()})
}

func (s *server) stream(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
	sess, out, ok := s.open(w, r, t, contract.ServerStream)
	if !ok {
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Vox-Session", sess.ID())
	w.WriteHeader(http.StatusOK)
	for f := range out {
		if f.IsControl(contract.CtlError) {
			continue
		}
		b, _ := json.Marshal(gateway.ToJSON(f))
		if _, err := fmt.Fprintf(w, "event: frame\ndata: %s\n\n", b); err != nil {
			sess.Cancel() // 写不出去说明客户端走了
			break
		}
		_ = rc.Flush()
	}
	<-sess.Done()
	done := map[string]string{}
	if err := sess.Err(); err != nil {
		done["error"] = err.Error()
	}
	b, _ := json.Marshal(done)
	fmt.Fprintf(w, "event: done\ndata: %s\n\n", b)
	_ = rc.Flush()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
