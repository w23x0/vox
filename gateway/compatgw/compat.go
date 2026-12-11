// Package compatgw 是对外兼容入口：让现成的 OpenAI / Anthropic 客户端（官方 SDK、各种插件）
// 把 base_url 指到 Vox 就能用，不用为 Vox 单独写适配。
//
//	POST /v1/chat/completions   OpenAI Chat Completions（chat.go）
//	POST /v1/responses          OpenAI Responses（responses.go）
//	POST /v1/messages           Anthropic Messages（messages.go）
//	POST /v1/audio/transcriptions  OpenAI 整段转写：上传 WAV，交给 Unary 识别模型（audio.go）
//	POST /v1/audio/speech       OpenAI 合成语音：文字交给 TTS 模型，回 wav / pcm（audio.go）
//	POST /v1/images/generations OpenAI 生图：文字提示交给生图模型，回 b64_json（images.go）
//	GET  /v1/models             全部 profile 和它们声明的能力、描述，附模型目录里查得到的信息（models.go）；
//	GET  /v1/models/{id}        带 anthropic-version 头时是 Anthropic 格式，否则 OpenAI 格式
//	GET  /v1/realtime           OpenAI Realtime WebSocket，映射到 Duplex 会话（realtime.go）
//	GET  /v1/realtime/translations  OpenAI Realtime Translation WebSocket，连续翻译（translations.go）
//
// 请求里的 model 一律是 Vox 的 profile 名。三种格式共用一条通路（本文件的 serve）：
// 各自把请求解析成 call（完整对话历史 + 参数），serve 打开会话、一条消息一帧送进去、收模型的文本，
// 再交给各自的 reply 写成非流式 JSON 或 SSE 事件。格式之间的差别只在「怎么解析」和「怎么写回」。
//
// 只兼容客户端真会用到的字段。会改变语义而 Vox 还做不到的参数（工具调用、多候选、图片输入……）
// 一律回 400，不悄悄忽略——客户端以为开了工具、模型其实没收到，比直接报错难排查得多。
// 只做协议翻译，逻辑都在 engine。
package compatgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// Paths 是本入口占用的路径，挂载方据此路由，并让鉴权失败时也用对应格式的错误。
// 以 / 结尾的是子树（ServeMux 的写法）："/v1/models/" 是单个模型。
var Paths = []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/models", "/v1/models/", "/v1/realtime", "/v1/realtime/translations",
	"/v1/audio/transcriptions", "/v1/audio/speech", "/v1/images/generations"}

// Owns 报告 path 是否属于本入口。
func Owns(path string) bool {
	for _, p := range Paths {
		if path == p || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) {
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

type server struct {
	resolve gateway.Resolver
	origins []string // 允许跨源升级 WebSocket 的浏览器来源（/v1/realtime、/v1/realtime/translations）
	// Realtime 的 response 边界判断（见 realtime.go），测试里调短。
	rtIdle, rtFirstWait time.Duration
}

// New 返回兼容入口的 handler。origins 是允许跨源连 /v1/realtime 的浏览器来源（scheme://host[:port]）。
//
// coder/websocket 默认只放行同源，这道检查保留，只把白名单加进去：外层 gateway.Guard 虽然已经查过 Origin，
// 但这里不该假设自己一定挂在 Guard 后面（和 wsgw 同理）。
func New(resolve gateway.Resolver, origins []string) http.Handler {
	s := &server{resolve: resolve, rtIdle: rtIdle, rtFirstWait: rtFirstWait}
	for _, o := range origins {
		s.origins = append(s.origins, gateway.NormalizeOrigin(o))
	}
	return s.mux()
}

func (s *server) mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.serve(chatDialect))
	mux.HandleFunc("POST /v1/responses", s.serve(responsesDialect))
	mux.HandleFunc("POST /v1/messages", s.serve(messagesDialect))
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /v1/models/{id}", s.model)
	mux.HandleFunc("GET /v1/realtime", s.realtime)
	mux.HandleFunc("GET /v1/realtime/translations", s.translations)
	mux.HandleFunc("POST /v1/audio/transcriptions", s.audioTranscriptions)
	mux.HandleFunc("POST /v1/audio/speech", s.audioSpeech)
	mux.HandleFunc("POST /v1/images/generations", s.imagesGenerations)
	return mux
}

// Deny 是给 gateway.Guard 用的拒绝响应：鉴权失败也用各自格式的错误，
// 官方 SDK 才能把它识别成 AuthenticationError 而不是解析失败。
func Deny(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if r.URL.Path == "/v1/messages" || strings.HasPrefix(r.URL.Path, "/v1/models") && isAnthropic(r) {
		messagesDialect.fail(w, status, "", msg)
		return
	}
	var code string
	if status == http.StatusUnauthorized {
		code = "invalid_api_key"
	}
	writeOpenAIError(w, status, code, msg)
}

// ---------- 公共通路 ----------

// call 是解析后的一次请求，各格式都归到这个形状。
type call struct {
	Model    string
	Messages []contract.Message // 完整对话历史，按顺序一条一帧
	Stream   bool
	// Params 交给 driver 的参数。名字统一用 Chat Completions 的（temperature、top_p、max_tokens、stop……），
	// 各格式在解析时换算过来——目前唯一的文本 driver 走的就是这套名字。
	Params map[string]any
	// Thread 是续接句柄（Responses 的 previous_response_id），见 contract.Call.Thread。
	Thread string
}

// meta 是一次响应的公共元数据。
type meta struct {
	ID      string // 会话 ID，各格式自己加前缀（chatcmpl-、resp_、msg_）
	Created time.Time
	Model   string
}

// reply 把模型输出写成某种格式。流式时依次调用 begin → delta… → end（或 abort）。
// 写失败由 events 记住，各方法不用自己检查。
//
// end 是这一轮的结束原因（driver 的 contract.CtlTurnEnd；没发就是 TurnStop），各格式换成自己的
// finish_reason / status / stop_reason。TurnError 不会走到 unary / end：serve 把它当成调用失败。
type reply interface {
	unary(w http.ResponseWriter, m meta, text string, u *contract.Usage, end contract.TurnEnd)
	begin(e *events, m meta)
	delta(e *events, text string)
	end(e *events, u *contract.Usage, end contract.TurnEnd)
	abort(e *events, err error) // 已经回了 200，只能在流里报错
}

// dialect 是一种兼容格式：怎么解析请求、怎么写错误。
type dialect struct {
	parse func(body []byte) (call, reply, error)
	// fail 写一个错误响应。code 是 OpenAI 式的机器可读错误码（model_not_found 等），可以为空。
	fail func(w http.ResponseWriter, status int, code, msg string)
}

func (s *server) serve(d dialect) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := s.resolve(r)
		if err != nil {
			failEngine(d, w, err)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			d.fail(w, http.StatusBadRequest, "", "read body: "+err.Error())
			return
		}
		c, rep, err := d.parse(body)
		if err != nil {
			d.fail(w, http.StatusBadRequest, "", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
			return
		}
		var params json.RawMessage
		if len(c.Params) > 0 {
			params, _ = json.Marshal(c.Params) // 值都来自 JSON 解码，不会失败
		}
		mode := contract.Unary
		if c.Stream {
			mode = contract.ServerStream
		}
		// 会话 ctx 取自 r.Context()：客户端断开 → 会话取消 → 上游请求中止。
		sess, err := t.Open(r.Context(), engine.OpenOptions{
			Profile: c.Model, Mode: mode, Params: params, Timeout: callTimeout, Thread: c.Thread,
		})
		if err != nil {
			failEngine(d, w, err)
			return
		}
		sub := sess.Subscribe(queue.Reliable, outBuf)
		sess.Start()
		// 一条消息一帧，按顺序送完整历史，送完关闭输入。
		// 空历史不在这里拦：交给 driver 判断（它回 ErrBadInput → 400），「什么算空输入」只有一个说法。
		for _, m := range c.Messages {
			if err := sess.Send(r.Context(), m.Frame()); err != nil {
				sess.Cancel()
				<-sess.Done()
				d.fail(w, http.StatusInternalServerError, "", err.Error())
				return
			}
		}
		sess.CloseInput()

		m := meta{ID: sess.ID(), Created: time.Now(), Model: c.Model}
		if c.Stream {
			stream(w, d, sess, sub.C(), rep, m)
			return
		}
		var text strings.Builder
		end := contract.TurnEnd{Reason: contract.TurnStop}
		for f := range sub.C() {
			if isTextDelta(f) {
				text.Write(f.Data)
			} else if te, ok := contract.ParseTurnEnd(f); ok {
				end = te
			}
		}
		<-sess.Done()
		err = sess.Err()
		if err == nil {
			err = turnErr(end)
		}
		if err != nil {
			failEngine(d, w, err)
			return
		}
		rep.unary(w, m, text.String(), usageOf(sess), end)
	}
}

// stream 写出 SSE。响应头推迟到第一个文本增量（或会话结束）才写：
// 空输入、上游鉴权失败这类一开始就出的错，还能用正常的 HTTP 状态码回给客户端，
// 而不是先回 200 再在流里报错——很多客户端只看状态码。
func stream(w http.ResponseWriter, d dialect, sess *engine.Session, out <-chan contract.Frame, rep reply, m meta) {
	e := &events{w: w, rc: http.NewResponseController(w)}
	started := false
	end := contract.TurnEnd{Reason: contract.TurnStop}
	begin := func() {
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		rep.begin(e, m)
	}
	for f := range out {
		if te, ok := contract.ParseTurnEnd(f); ok {
			end = te
			continue
		}
		if e.err != nil || !isTextDelta(f) || len(f.Data) == 0 {
			continue // 写失败后继续把订阅读空，免得 hub 那边堵住
		}
		if !started {
			begin()
		}
		rep.delta(e, string(f.Data))
		if e.err != nil {
			sess.Cancel() // 写不出去说明客户端走了
		}
	}
	<-sess.Done()
	if e.err != nil {
		return
	}
	err := sess.Err()
	if err == nil {
		err = turnErr(end)
	}
	if err != nil && !started {
		failEngine(d, w, err)
		return
	}
	if !started {
		begin()
	}
	if err != nil {
		rep.abort(e, err)
		return
	}
	rep.end(e, usageOf(sess), end)
}

// turnErr 把 driver 报的「这一轮出错」（TurnError）当成调用失败：HTTP 兼容接口只有一轮，
// 这一轮错了就是整个请求错了，按上游故障（502）回，带上 driver 给的错误码。其余原因返回 nil。
func turnErr(t contract.TurnEnd) error {
	if t.Reason != contract.TurnError {
		return nil
	}
	return &contract.UpstreamError{Class: contract.UpstreamFailure, Code: t.Code, Message: t.Message}
}

// events 写 SSE 事件，并记住第一次写失败。
type events struct {
	w   http.ResponseWriter
	rc  *http.ResponseController
	err error
}

// send 写一个事件。name 为空时只写 data 行（Chat Completions 的写法）。
func (e *events) send(name string, v any) {
	if e.err != nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		e.err = err
		return
	}
	if name != "" {
		_, e.err = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", name, b)
	} else {
		_, e.err = fmt.Fprintf(e.w, "data: %s\n\n", b)
	}
	if e.err == nil {
		_ = e.rc.Flush()
	}
}

// isTextDelta 挑出模型输出的文本增量。控制帧（含内核的 error 帧）不算——错误统一看 sess.Err()。
func isTextDelta(f contract.Frame) bool {
	return f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == "")
}

func usageOf(sess *engine.Session) *contract.Usage {
	if u, ok := sess.Usage(); ok {
		return &u
	}
	return nil
}

// maxOnceOut 是 runOnce 收的输出上限（字节），防止模型出个没完把内存吃光。约 20 分钟 48 kHz 语音、几十张大图。
const maxOnceOut = 128 << 20

// runOnce 跑一次 Unary / ServerStream 调用（合成语音、生图）：送完 in、关掉输入，收齐全部非控制输出帧，
// 返回它们和用量。driver 报的 TurnError 当成调用失败。计费和别的接口一样由 engine 在会话结束时记。
func runOnce(ctx context.Context, t *engine.Tenant, o engine.OpenOptions, in []contract.Frame) ([]contract.Frame, *contract.Usage, error) {
	sess, err := t.Open(ctx, o)
	if err != nil {
		return nil, nil, err
	}
	sub := sess.Subscribe(queue.Reliable, outBuf)
	sess.Start()
	for _, f := range in {
		if err := sess.Send(ctx, f); err != nil {
			sess.Cancel()
			<-sess.Done()
			return nil, nil, err
		}
	}
	sess.CloseInput()
	var out []contract.Frame
	size, tooBig := 0, false
	end := contract.TurnEnd{Reason: contract.TurnStop}
	for f := range sub.C() {
		if te, ok := contract.ParseTurnEnd(f); ok {
			end = te
			continue
		}
		if f.Kind == contract.KindControl || tooBig {
			continue // 超限后继续把订阅读空，免得 hub 那边堵住
		}
		if size += len(f.Data); size > maxOnceOut {
			tooBig = true
			sess.Cancel()
			continue
		}
		out = append(out, f)
	}
	<-sess.Done()
	if tooBig {
		return nil, nil, fmt.Errorf("the model's output exceeded %d MB", maxOnceOut>>20)
	}
	err = sess.Err()
	if err == nil {
		err = turnErr(end)
	}
	if err == nil && errors.Is(sub.Err(), hub.ErrSlowConsumer) {
		err = errors.New("the model's output overflowed the gateway buffer")
	}
	return out, usageOf(sess), err
}

// ---------- 请求解析的公共部分 ----------

// errBadRequest 标记「请求格式有误」，回 400。
var errBadRequest = errors.New("bad request")

func badRequest(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, a...))
}

// fields 是请求体的顶层字段。解析时逐个 take 走，剩下的就是没认领的。
type fields map[string]json.RawMessage

func decodeFields(body []byte) (fields, error) {
	var f fields
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, badRequest("bad JSON: %v", err)
	}
	if f == nil {
		return nil, badRequest("request body must be a JSON object")
	}
	return f, nil
}

// take 取走一个字段并解码进 v。字段不存在或为 null 时 v 不变，返回 false。
func (f fields) take(key string, v any) (bool, error) {
	b, ok := f[key]
	delete(f, key)
	if !ok || string(b) == "null" {
		return false, nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, badRequest("field %q: %v", key, err)
	}
	return true, nil
}

// param 取走一个数值/字符串类参数，原样放进 params[as]。
func (f fields) param(key, as string, params map[string]any) error {
	var v any
	ok, err := f.take(key, &v)
	if ok {
		params[as] = v
	}
	return err
}

// rejectUnless 取走一个字段；字段存在且 ok 判它不是「等于没开」的取值时报 400。
// 用于 tools: []、tool_choice: "none" 这类客户端常带默认值、但非默认值会改变语义的参数。
func (f fields) rejectUnless(key string, ok func(json.RawMessage) bool, why string) error {
	b, present := f[key]
	delete(f, key)
	if !present || string(b) == "null" || ok(b) {
		return nil
	}
	return badRequest("parameter %q is not supported: %s", key, why)
}

// drop 取走只是提示性质、不影响输出的字段（user、metadata……）。
func (f fields) drop(keys ...string) {
	for _, k := range keys {
		delete(f, k)
	}
}

// rest 在所有已知字段都取走后调用：还有剩的就是不支持的参数。
func (f fields) rest() error {
	if len(f) == 0 {
		return nil
	}
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return badRequest("unsupported parameter(s): %s", strings.Join(keys, ", "))
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// 「等于没开」的判定。
func isEmptyArray(b json.RawMessage) bool {
	var a []json.RawMessage
	return json.Unmarshal(b, &a) == nil && len(a) == 0
}

func oneOf(s string, vals ...string) bool {
	for _, v := range vals {
		if s == v {
			return true
		}
	}
	return false
}

// isOneOf 判断取值是不是这几个字符串之一。
func isOneOf(vals ...string) func(json.RawMessage) bool {
	return func(b json.RawMessage) bool {
		var s string
		return json.Unmarshal(b, &s) == nil && oneOf(s, vals...)
	}
}

// isTypeOf 判断形如 {"type":"none"} 的对象（多余的键不管）。
func isTypeOf(vals ...string) func(json.RawMessage) bool {
	return func(b json.RawMessage) bool {
		var o struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(b, &o) == nil && oneOf(o.Type, vals...)
	}
}

// normRole 把各家的角色名归一。developer 是新版 OpenAI 对推理模型用的 system，语义相同。
func normRole(role string, allowed ...string) (string, error) {
	if role == "developer" {
		role = contract.RoleSystem
	}
	if oneOf(role, allowed...) {
		return role, nil
	}
	return "", fmt.Errorf("role %q is not supported", role)
}

// parseContent 把「字符串，或片段数组」形式的内容转成文本片段。
// textTypes 是这种格式里算作纯文本的片段类型；片段上的其他键（cache_control、annotations……）不影响内容，忽略。
// 其他类型的片段（图片、文件、工具调用……）直接报错，见 contract.Part 的说明。
func parseContent(raw json.RawMessage, textTypes ...string) ([]contract.Part, error) {
	out := []contract.Part{}
	c := strings.TrimSpace(string(raw))
	switch {
	case c == "" || c == "null":
	case c[0] == '"':
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, fmt.Errorf("content: %v", err)
		}
		out = append(out, contract.Part{Type: contract.PartText, Text: text})
	case c[0] == '[':
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, fmt.Errorf("content: %v", err)
		}
		for j, p := range parts {
			if !oneOf(p.Type, textTypes...) {
				return nil, fmt.Errorf("content[%d]: part type %q is not supported", j, p.Type)
			}
			out = append(out, contract.Part{Type: contract.PartText, Text: p.Text})
		}
	default:
		return nil, errors.New("content must be a string or an array of parts")
	}
	return out, nil
}

// ---------- 错误 ----------

func failEngine(d dialect, w http.ResponseWriter, err error) {
	status, code := classify(err)
	d.fail(w, status, code, err.Error())
}

// classify 把引擎/会话错误映射成 HTTP 状态码和 OpenAI 式错误码。
// 上游错误（contract.UpstreamError）的状态码按 driver 归的类（见 gateway.HTTPStatus），错误码原样用厂商的
// （如 Arrearage），客户端拿到就知道该去哪儿处理。
func classify(err error) (status int, code string) {
	status = gateway.HTTPStatus(err)
	var ue *contract.UpstreamError
	switch {
	case errors.As(err, &ue):
		code = ue.Code
	case errors.Is(err, engine.ErrUnknownProfile):
		code = "model_not_found"
	case errors.Is(err, contract.ErrThreadNotFound):
		code = "thread_not_found"
	}
	return status, code
}

func openAIErrorType(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

func openAIErrorBody(status int, code, msg string) map[string]any {
	var c any
	if code != "" {
		c = code
	}
	return map[string]any{"message": msg, "type": openAIErrorType(status), "code": c, "param": nil}
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": openAIErrorBody(status, code, msg)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
