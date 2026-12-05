// Package openaigw 是 OpenAI Chat Completions 兼容入口：让现成的 OpenAI 客户端（官方 SDK、
// 各种插件）把 base_url 指到 Vox 就能用，不用为 Vox 单独写适配。
//
//	POST /v1/chat/completions   请求里的 model 就是 Vox 的 profile 名
//	GET  /v1/models             列出当前租户能做文本调用的 profile
//
// 只兼容客户端真会用到的字段：messages（字符串或文本片段数组）、stream、stream_options.include_usage；
// 其余字段（temperature、max_tokens……）原样作为 Params 交给 driver，由 driver 决定认不认。
// 只做协议翻译，逻辑都在 engine。
package openaigw

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/queue"
)

// Paths 是本入口占用的路径，挂载方据此路由，并让鉴权失败时也用 OpenAI 的错误格式。
var Paths = []string{"/v1/chat/completions", "/v1/models"}

// Owns 报告 path 是否属于本入口。
func Owns(path string) bool {
	for _, p := range Paths {
		if path == p {
			return true
		}
	}
	return false
}

const (
	// 单次调用的整体超时，防止上游挂死时请求永远不结束。比 httpgw 的长：
	// 兼容客户端常拿它做长文翻译、长回答，流式几分钟是正常的。
	callTimeout = 5 * time.Minute
	// 请求体上限。多轮历史会越积越长，给得比 httpgw 宽。
	maxBody = 8 << 20
	// 订阅缓冲：Reliable 订阅者满了会被踢，文本增量帧很小，给足余量。
	outBuf = 4096
)

type server struct{ resolve gateway.Resolver }

// New 返回兼容入口的 handler。
func New(resolve gateway.Resolver) http.Handler {
	s := &server{resolve: resolve}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.withTenant(s.chat))
	mux.HandleFunc("GET /v1/models", s.withTenant(s.models))
	return mux
}

func (s *server) withTenant(h func(http.ResponseWriter, *http.Request, *engine.Tenant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := s.resolve(r)
		if err != nil {
			writeEngineErr(w, err)
			return
		}
		h(w, r, t)
	}
}

// ---------- /v1/models ----------

// models 只列能做文本调用的 profile：声明了 Unary 或 ServerStream 的，
// 以及没声明能力的（echo 这类，按约定能用就列出来，让客户端自己试）。
// 只支持 Duplex 的（实时语音翻译）对 Chat Completions 客户端没有意义，列出来只会让人选错。
func (s *server) models(w http.ResponseWriter, _ *http.Request, t *engine.Tenant) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	for _, p := range t.Profiles() {
		if p.Spec != nil && !hasTextMode(p.Spec.Modes) {
			continue
		}
		data = append(data, model{ID: p.Name, Object: "model", OwnedBy: "vox"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func hasTextMode(modes []contract.Mode) bool {
	for _, m := range modes {
		if m == contract.Unary || m == contract.ServerStream {
			return true
		}
	}
	return false
}

// ---------- /v1/chat/completions ----------

// chatRequest 是解析后的请求。没认领的字段全部进 Params。
type chatRequest struct {
	Model        string
	Messages     []contract.Message
	Stream       bool
	IncludeUsage bool
	Params       json.RawMessage
}

// errBadRequest 标记"请求格式有误"，回 400。
var errBadRequest = errors.New("bad request")

func badRequest(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, a...))
}

// parseRequest 把 OpenAI 请求体翻译成 Vox 的调用参数。
func parseRequest(body []byte) (chatRequest, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return chatRequest{}, badRequest("bad JSON: %v", err)
	}
	var req chatRequest
	take := func(key string, v any) error {
		b, ok := raw[key]
		delete(raw, key)
		if !ok || string(b) == "null" {
			return nil
		}
		if err := json.Unmarshal(b, v); err != nil {
			return badRequest("field %q: %v", key, err)
		}
		return nil
	}
	var msgs []wireMessage
	var opts struct {
		IncludeUsage bool `json:"include_usage"`
	}
	for _, err := range []error{
		take("model", &req.Model),
		take("messages", &msgs),
		take("stream", &req.Stream),
		take("stream_options", &opts),
	} {
		if err != nil {
			return chatRequest{}, err
		}
	}
	if req.Model == "" {
		return chatRequest{}, badRequest("model is required")
	}
	req.IncludeUsage = opts.IncludeUsage
	for i, m := range msgs {
		cm, err := m.toContract()
		if err != nil {
			return chatRequest{}, badRequest("messages[%d]: %v", i, err)
		}
		req.Messages = append(req.Messages, cm)
	}
	// 空 messages 不在这里拦：交给 driver 判断（它回 ErrBadInput → 400），
	// 这样"什么算空输入"只有 driver 一个说法。
	if len(raw) > 0 {
		b, err := json.Marshal(raw)
		if err != nil {
			return chatRequest{}, err
		}
		req.Params = b
	}
	return req, nil
}

// wireMessage 是 OpenAI 的一条消息。content 可能是字符串、片段数组或 null，先按原样收下。
type wireMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
}

func (m wireMessage) toContract() (contract.Message, error) {
	role := m.Role
	switch role {
	case contract.RoleSystem, contract.RoleUser, contract.RoleAssistant, contract.RoleTool:
	case "developer":
		// 新版 OpenAI 客户端对推理模型用 developer 代替 system，语义相同。
		role = contract.RoleSystem
	default:
		return contract.Message{}, fmt.Errorf("unknown role %q", m.Role)
	}
	if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
		return contract.Message{}, errors.New("tool_calls are not supported yet")
	}
	out := contract.Message{Role: role, Content: []contract.Part{}}
	c := strings.TrimSpace(string(m.Content))
	switch {
	case c == "" || c == "null":
	case c[0] == '"':
		var text string
		if err := json.Unmarshal(m.Content, &text); err != nil {
			return contract.Message{}, fmt.Errorf("content: %v", err)
		}
		out.Content = append(out.Content, contract.Part{Type: contract.PartText, Text: text})
	case c[0] == '[':
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return contract.Message{}, fmt.Errorf("content: %v", err)
		}
		for j, p := range parts {
			if p.Type != contract.PartText {
				return contract.Message{}, fmt.Errorf("content[%d]: part type %q is not supported", j, p.Type)
			}
			out.Content = append(out.Content, contract.Part{Type: contract.PartText, Text: p.Text})
		}
	default:
		return contract.Message{}, errors.New("content must be a string or an array of parts")
	}
	return out, nil
}

func (s *server) chat(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
	body, err := readBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	req, err := parseRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "), nil)
		return
	}
	mode := contract.Unary
	if req.Stream {
		mode = contract.ServerStream
	}
	// 会话 ctx 取自 r.Context()：客户端断开 → 会话取消 → 上游请求中止。
	sess, err := t.Open(r.Context(), engine.OpenOptions{Profile: req.Model, Mode: mode, Params: req.Params, Timeout: callTimeout})
	if err != nil {
		writeEngineErr(w, err)
		return
	}
	sub := sess.Subscribe(queue.Reliable, outBuf)
	sess.Start()
	// 一条消息一帧，按顺序送完整历史，送完关闭输入。
	for _, m := range req.Messages {
		if err := sess.Send(r.Context(), m.Frame()); err != nil {
			sess.Cancel()
			<-sess.Done()
			writeError(w, http.StatusInternalServerError, err.Error(), nil)
			return
		}
	}
	sess.CloseInput()

	c := completion{
		ID:      "chatcmpl-" + sess.ID(),
		Created: time.Now().Unix(),
		Model:   req.Model,
	}
	if req.Stream {
		s.stream(w, sess, sub.C(), c, req.IncludeUsage)
		return
	}
	var text strings.Builder
	for f := range sub.C() {
		if isTextDelta(f) {
			text.Write(f.Data)
		}
	}
	<-sess.Done()
	if err := sess.Err(); err != nil {
		writeEngineErr(w, err)
		return
	}
	resp := map[string]any{
		"id": c.ID, "object": "chat.completion", "created": c.Created, "model": c.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": text.String()},
			"finish_reason": "stop", // 拿不到上游的真实原因（如 length），统一报 stop
		}},
	}
	if u, ok := sess.Usage(); ok {
		resp["usage"] = wireUsage(u)
	}
	writeJSON(w, http.StatusOK, resp)
}

// isTextDelta 挑出模型输出的文本增量。控制帧（含内核的 error 帧）不算——错误统一看 sess.Err()。
func isTextDelta(f contract.Frame) bool {
	return f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == "")
}

// completion 是一次响应的公共元数据，非流式和每个流式块都带。
type completion struct {
	ID      string
	Created int64
	Model   string
}

func (c completion) chunk(delta map[string]string, finish *string) map[string]any {
	return map[string]any{
		"id": c.ID, "object": "chat.completion.chunk", "created": c.Created, "model": c.Model,
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

// stream 写出 SSE。响应头推迟到第一个文本增量（或会话结束）才写：
// 空输入、上游鉴权失败这类一开始就出的错，还能用正常的 HTTP 状态码回给客户端，
// 而不是先回 200 再在流里报错——很多客户端只看状态码。
func (s *server) stream(w http.ResponseWriter, sess *engine.Session, out <-chan contract.Frame, c completion, includeUsage bool) {
	rc := http.NewResponseController(w)
	started := false
	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		_ = rc.Flush()
		return true
	}
	begin := func() bool {
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		return send(c.chunk(map[string]string{"role": "assistant", "content": ""}, nil))
	}
	ok := true
	for f := range out {
		if !ok || !isTextDelta(f) {
			continue // 写失败后继续把订阅读空，免得 hub 那边堵住
		}
		if !started && !begin() {
			ok = false
		}
		if ok && !send(c.chunk(map[string]string{"content": string(f.Data)}, nil)) {
			ok = false
		}
		if !ok {
			sess.Cancel() // 写不出去说明客户端走了
		}
	}
	<-sess.Done()
	if !ok {
		return
	}
	err := sess.Err()
	if err != nil && !started {
		writeEngineErr(w, err)
		return
	}
	if !started && !begin() {
		return
	}
	if err != nil {
		// 已经回了 200，只能在流里报错。官方 SDK 看到带 error 的 data 会抛异常。
		_, typ, ecode := classify(err)
		send(map[string]any{"error": map[string]any{"message": err.Error(), "type": typ, "code": ecode}})
		return
	}
	stop := "stop"
	if !send(c.chunk(map[string]string{}, &stop)) {
		return
	}
	if u, ok := sess.Usage(); includeUsage && ok {
		send(map[string]any{
			"id": c.ID, "object": "chat.completion.chunk", "created": c.Created, "model": c.Model,
			"choices": []any{}, "usage": wireUsage(u),
		})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

func wireUsage(u contract.Usage) map[string]int64 {
	return map[string]int64{
		"prompt_tokens":     u.InputTokens,
		"completion_tokens": u.OutputTokens,
		"total_tokens":      u.InputTokens + u.OutputTokens,
	}
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("read body: %v", err)
	}
	return b, nil
}

// ---------- 错误 ----------

// classify 把引擎/会话错误映射成 HTTP 状态码、OpenAI 错误 type 和 code。
func classify(err error) (status int, typ string, code any) {
	status = gateway.HTTPStatus(err)
	switch {
	case errors.Is(err, engine.ErrUnknownProfile):
		code = "model_not_found"
	case errors.Is(err, contract.ErrThreadNotFound):
		code = "thread_not_found"
	}
	return status, errorType(status), code
}

func errorType(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

func writeEngineErr(w http.ResponseWriter, err error) {
	status, _, code := classify(err)
	writeError(w, status, err.Error(), code)
}

func writeError(w http.ResponseWriter, status int, msg string, code any) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": msg, "type": errorType(status), "code": code,
	}})
}

// Deny 是给 gateway.Guard 用的拒绝响应：鉴权失败也用 OpenAI 的错误格式，
// 客户端（如官方 SDK）才能把它识别成 AuthenticationError 而不是解析失败。
func Deny(w http.ResponseWriter, _ *http.Request, status int, msg string) {
	var code any
	if status == http.StatusUnauthorized {
		code = "invalid_api_key"
	}
	writeError(w, status, msg, code)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
