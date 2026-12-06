package compatgw

// OpenAI Realtime（GA 版）WebSocket：
//
//	GET /v1/realtime?model=<profile>[&params=<url 编码的 JSON>]
//
// 一条连接 = 一个 Duplex 会话。官方 SDK 连得上（openai-python 的 client.realtime.connect、
// openai-node 的 OpenAIRealtimeWebSocket），事件形状对照 openai-python 3.65 里由 OpenAPI 生成的
// types/realtime（GA 事件名：response.output_audio.delta、response.output_text.delta……）。
//
// # 会话
//
// Vox 会话推迟到第一次真正用到时才打开（第一段音频、第一次 response.create）：
// Call.Params 在打开时就定死，而客户端惯例是连上后先发 session.update 配音色、语种。
// 打开之后再改「要传给模型」的字段（instructions、voice、识别语种）回 error；只影响网关行为的字段
// （输出模态、断句模式、是否推原文识别）随时可改。
//
// 交给 driver 的参数：?params= 里的 JSON 对象（和 /v1/ws 一样，driver 自己的参数名，如 livetranslate 的
// target_language），再叠上 audio.output.voice → voice、audio.input.transcription.language → source_language。
// instructions 在会话打开后作为一条 system 消息帧送进去。
//
// # 断句：两种模式
//
// Vox 的实时模型自己断句、自己决定什么时候说话（和 OpenAI 的 server_vad 是一回事），所以：
//
//   - turn_detection = server_vad / semantic_vad（默认）：append 的音频立刻流给模型；模型一有输出，
//     网关就自动开一个 response 装它。commit / clear 回 error（音频早已交给模型，收不回来）。
//   - turn_detection = null（手动，按住说话）：append 只在网关里攒着；commit 把攒下的音频变成一个用户条目，
//     clear 丢掉；条目（含 conversation.item.create 的文本）等到 response.create 才送进模型。
//     这样模型只听得到提交了的音频，和 OpenAI 的手动模式语义一致。
//
// # response 的边界
//
// driver 发 contract.CtlTurnEnd 时，收到就立即结束 response，status 按原因：
//
//	stop            completed
//	length          incomplete，status_details.reason = max_output_tokens
//	content_filter  incomplete，status_details.reason = content_filter
//	interrupted     cancelled，status_details.reason = turn_detected
//	error           failed，status_details.error 带 driver 给的错误码
//
// 一条连接上见过一次 turn_end 之后，就不再按「安静」猜边界。没发过 turn_end 的 driver 保留兜底：
// 模型安静 rtIdle（1 秒）就收尾。两种情况下 response.create 之后迟迟没有输出都等 rtFirstWait（10 秒）。
// 译文字幕（Caption，target）换了一句话 ID，也算上一轮结束。response.cancel 给模型发 CtlInterrupt，
// 之后模型的残余输出丢弃，直到被取消那一轮的 turn_end、或模型安静下来。cancel 之后紧接着 response.create 时：
// 发过 turn_end 的 driver 继续丢到那个 turn_end 为止（driver 按顺序处理输入，打断的回应一定排在新条目的回答前面），
// 那个 turn_end 不收掉新开的 response；没发过 turn_end 的 driver 没有边界可等，只把已经排在队列里的残余丢掉就解除，
// 还没到的残余会落进新的 response。
//
// turn_end 走控制订阅，音频走另一条订阅；处理 turn_end 前先把音频订阅里已经到了的帧写完
// （hub 按 Put 顺序同步投递到各订阅，所以这一轮的音频此时都已在队列里）。
//
// # 输出映射
//
//	PCM16 音频帧          response.output_audio.delta（重采样到 24 kHz）；输出模态是 text 时丢弃
//	纯文本增量帧           response.output_audio_transcript.delta（模态 audio）/ response.output_text.delta（模态 text）
//	Caption target 快照   同上，按快照算出增量；模型改写已出的字时增量停发，*.done 里给定稿全文
//	Caption source 快照   conversation.item.input_audio_transcription.delta / .completed（开了 transcription 才推）
//	message 帧            不当输出（和 HTTP 兼容接口一致：模型的文本输出就是文本增量帧）
//
// 用户文本条目作为纯文本帧送进模型（契约里纯文本帧 = 一句用户输入），system / assistant 条目作为 message 帧。
//
// # 不支持（一律回 error 事件，不悄悄忽略）
//
// 工具调用、MCP、图片 / 音频内容条目、out-of-band response（response.input / conversation:"none"）、
// 单次 response 的 instructions、输出长度上限、VAD 调参（threshold、silence_duration_ms……）、
// create_response / interrupt_response = false、降噪、语速、G.711（pcmu / pcma）、条目删除 / 截断 / 读取、
// WebRTC 专用的 output_audio_buffer.clear、加入通话（?call_id=）。
// 转写会话（?intent=transcription）是另一套事件，见 transcription.go。
// 原因写在各自的错误消息里。
//
// # 鉴权
//
// 和其他接口一样认 Authorization: Bearer / x-api-key（gateway.Guard）。浏览器的 WebSocket API 设不了请求头，
// OpenAI 的做法是把 key 放进子协议 "openai-insecure-api-key.<key>"（同时带 "realtime"），openai-node 在浏览器里
// 就这么连；Guard 对 /v1/realtime 也认这个子协议，服务端只回选 "realtime"，令牌不会被回显。
// 浏览器请求照样受 Origin 白名单约束。

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/media/resample"
	"github.com/w23x0/Vox/queue"
)

const (
	rtRate         = 24000 // OpenAI Realtime 的 audio/pcm 固定 24 kHz 单声道
	rtReadLimit    = 15 << 20
	rtMaxBuffered  = 5 * 60 * rtRate * 2 // 手动模式下攒着没送出的音频上限：5 分钟
	rtChunk        = rtRate / 10 * 2     // 提交的音频按 100 ms 一帧送进模型
	rtAudioBuf     = 100                 // 输出音频订阅，满了丢旧
	rtOtherBuf     = 1024                // 文本/控制订阅，满了踢掉
	rtWriteTimeout = 5 * time.Second
	rtIdle         = time.Second
	rtFirstWait    = 10 * time.Second
	rtSubprotocol  = "realtime"
)

// rtConfig 是 session.update 能改的那部分会话配置。
type rtConfig struct {
	Instructions string
	Modalities   []string // ["audio"] 或 ["text"]
	Voice        string   // 空 = 模型默认
	Transcribe   bool     // 推原文识别事件
	TransModel   string   // 原样回显
	Language     string   // 原文语种 → params.source_language
	ServerTurns  bool     // true = 模型自己断句；false = 手动 commit
	TurnType     string   // server_vad / semantic_vad，原样回显
}

func (s *server) realtime(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query(); q.Has("intent") {
		if q.Get("intent") != "transcription" {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_value", fmt.Sprintf("unknown intent %q; only transcription", q.Get("intent")))
			return
		}
		s.transcription(w, r)
		return
	}
	st, ok := s.acceptWS(w, r, false)
	if !ok {
		return
	}
	defer st.c.CloseNow()
	rc := &rtConn{
		rtWriter: rtWriter{c: st.c, id: "sess_" + randID()},
		tenant:   st.tenant, model: st.model, inFmt: st.inFmt, outFmt: st.outFmt, params: st.params,
		srcItems: map[string]*srcItem{}, idleAfter: s.rtIdle, firstWait: s.rtFirstWait,
	}
	if st.inFmt != nil {
		rc.inRS, _ = resample.New(rtRate, st.inFmt.Rate, 1) // 采样率在 rtAudioFormat 里已经是正数
	}
	if st.outFmt != nil {
		rc.outRS, _ = resample.New(st.outFmt.Rate, rtRate, 1)
	}
	rc.cfg = rtConfig{ServerTurns: true, TurnType: "server_vad", Modalities: []string{"text"}}
	if st.outFmt != nil {
		rc.cfg.Modalities = []string{"audio"}
	}
	rc.run(r.Context())
}

// wsSetup 是一条 Realtime 类 WebSocket（/v1/realtime、/v1/realtime/translations）建立后的公共状态。
type wsSetup struct {
	c             *websocket.Conn
	tenant        *engine.Tenant
	model         string
	inFmt, outFmt *contract.AudioFormat // nil = 模型不收 / 不出音频
	params        map[string]any        // ?params=
}

// acceptWS 做两个 Realtime 接口共用的检查（租户、model、profile 能做 Duplex、音频格式、?params=）并完成升级。
// 检查不过时按 OpenAI 格式回 HTTP 错误、ok 为 false。needAudioIn 要求模型收音频（翻译接口只有音频输入）。
func (s *server) acceptWS(w http.ResponseWriter, r *http.Request, needAudioIn bool) (st wsSetup, ok bool) {
	t, err := s.resolve(r)
	if err != nil {
		status, code := classify(err)
		writeOpenAIError(w, status, code, err.Error())
		return st, false
	}
	q := r.URL.Query()
	switch {
	case q.Has("call_id"):
		writeOpenAIError(w, http.StatusBadRequest, "unsupported_parameter", "joining a call (call_id) is not supported: Vox has no SIP/WebRTC call sessions")
		return st, false
	case q.Has("intent"):
		writeOpenAIError(w, http.StatusBadRequest, "unsupported_parameter", "intent is only accepted on /v1/realtime (intent=transcription)")
		return st, false
	}
	model := q.Get("model")
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "missing_model", "the model query parameter is required (a Vox profile name)")
		return st, false
	}
	spec, found := findProfile(t, model)
	if !found {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("%v: %q", engine.ErrUnknownProfile, model))
		return st, false
	}
	if spec != nil && !slices.Contains(spec.Modes, contract.Duplex) {
		writeOpenAIError(w, http.StatusBadRequest, "unsupported_model", fmt.Sprintf("model %q does not support realtime (duplex) sessions", model))
		return st, false
	}
	inFmt, err := rtAudioFormat(spec, false)
	var outFmt *contract.AudioFormat
	if err == nil {
		outFmt, err = rtAudioFormat(spec, true)
	}
	if err == nil && needAudioIn && inFmt == nil {
		err = fmt.Errorf("model %q does not accept audio input", model)
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "unsupported_model", err.Error())
		return st, false
	}
	params := map[string]any{}
	if p := q.Get("params"); p != "" {
		if err := json.Unmarshal([]byte(p), &params); err != nil || params == nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_value", "params must be a JSON object")
			return st, false
		}
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.origins, Subprotocols: []string{rtSubprotocol}})
	if err != nil {
		return st, false // Accept 已经写了响应
	}
	c.SetReadLimit(rtReadLimit)
	return wsSetup{c: c, tenant: t, model: model, inFmt: inFmt, outFmt: outFmt, params: params}, true
}

// rtAudioFormat 决定内核侧一路音频的格式。模型没声明能力时按 24 kHz 单声道 PCM16（不重采样）；
// 声明了但这一路为 nil 时返回 nil（模型不收 / 不出音频）。
func rtAudioFormat(spec *contract.Spec, out bool) (*contract.AudioFormat, error) {
	if spec == nil {
		return &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtRate, Channels: 1}, nil
	}
	p := spec.AudioIn
	if out {
		p = spec.AudioOut
	}
	if p == nil {
		return nil, nil
	}
	f := *p
	if f.Rate == 0 {
		f.Rate = rtRate
	}
	if f.Channels == 0 {
		f.Channels = 1
	}
	if f.Codec != contract.CodecPCM16 || f.Channels != 1 {
		return nil, fmt.Errorf("the model's audio is %s/%d ch; the realtime gateway only bridges mono PCM16", f.Codec, f.Channels)
	}
	return &f, nil
}

// rtConn 是一条 Realtime 连接的全部状态。只有 run 所在的 goroutine 碰它（读 goroutine 只往 channel 里送原始消息），
// 所以不需要锁；它也是这条连接唯一的写者。
type rtConn struct {
	rtWriter
	ctx       context.Context
	tenant    *engine.Tenant
	model     string
	inFmt     *contract.AudioFormat // nil = 模型不收音频
	outFmt    *contract.AudioFormat // nil = 模型不出音频
	params    map[string]any        // ?params=
	cfg       rtConfig
	idleAfter time.Duration
	firstWait time.Duration

	lastItem string // 最近一个条目的 ID，填 previous_item_id

	sess          *engine.Session // nil = 还没打开
	audio, other  *hub.Subscription
	inRS, outRS   *resample.Resampler
	inSeq, inTS   uint64
	pending       []contract.Frame // 等 response.create 才送进模型的条目
	pendingBytes  int
	buf           []byte              // 手动模式下攒着的音频（24 kHz PCM16）
	awaitingTrans []string            // 手动模式提交的音频条目，等原文字幕来认领
	srcItems      map[string]*srcItem // 原文字幕 ID → 对应的用户条目

	resp        *rtResponse
	muted       bool // response.cancel 之后丢弃残余输出
	idle        *time.Timer
	turnSignals bool // driver 发过 turn_end：response 的结束听它的，不再按安静猜

	usedIn, usedOut int64 // 已经在 response.done 里报过的用量
}

// srcItem 是一句原文字幕对应的用户条目，以及已经作为识别增量发出去的文本。
type srcItem struct{ id, sent string }

// rtResponse 是一个进行中的 response。它最多装一个 assistant 条目、一个内容片段。
type rtResponse struct {
	id         string
	modalities []string
	metadata   any
	item       string // 空 = 还没有输出
	audioPart  bool
	text       string // 已经发出的文本增量拼起来
	caption    string // 正在装的译文字幕 ID
	capStart   int    // 字幕从 text 的哪个位置开始（之前可能已有文本增量）
	final      string // 定稿全文（模型改写过字幕时和 text 不同）
	finalSet   bool
}

type rtMsg struct {
	typ  websocket.MessageType
	data []byte
}

func (rc *rtConn) run(ctx context.Context) {
	rc.ctx = ctx
	rc.idle = time.NewTimer(time.Hour)
	rc.idle.Stop()
	msgs := make(chan rtMsg)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(msgs)
		for {
			// 读用 Background：coder/websocket 在 Read 的 ctx 取消时会直接关连接。退出靠连接关闭（handler 返回时 CloseNow）。
			typ, data, err := rc.c.Read(context.Background())
			if err != nil {
				return
			}
			select {
			case msgs <- rtMsg{typ, data}:
			case <-stop:
				return
			}
		}
	}()
	defer func() {
		if rc.sess != nil {
			rc.sess.Cancel()
		}
	}()

	rc.send(map[string]any{"type": "session.created", "session": rc.sessionObject()})
	for rc.writeErr == nil {
		var ac, oc <-chan contract.Frame
		if rc.audio != nil {
			ac = rc.audio.C()
		}
		if rc.other != nil {
			oc = rc.other.C()
		}
		select {
		case m, ok := <-msgs:
			if !ok {
				return // 客户端走了；defer 取消会话
			}
			rc.handle(m)
		case f, ok := <-ac:
			if !ok {
				rc.audio = nil
				continue
			}
			rc.output(f)
		case f, ok := <-oc:
			if !ok {
				rc.ended()
				return
			}
			rc.output(f)
		case <-rc.idle.C:
			if rc.resp != nil {
				rc.finishResponse("completed", "", nil)
			}
			rc.muted = false
		}
	}
}

// ended 在会话输出关闭时调用：会话结束了（模型返回、出错，或本连接订阅跟不上被踢）。
func (rc *rtConn) ended() {
	slow := errors.Is(rc.other.Err(), hub.ErrSlowConsumer)
	rc.sess.Cancel()
	<-rc.sess.Done()
	if rc.audio != nil {
		for f := range rc.audio.C() { // hub 关闭时音频订阅也会关，这里把剩下的写完
			rc.output(f)
		}
	}
	err := rc.sess.Err()
	if slow {
		err = errors.New("client fell behind: the realtime connection could not keep up with model output")
	}
	if rc.resp != nil {
		if err != nil {
			rc.finishResponse("failed", "", rc.errorObject(err))
		} else {
			rc.finishResponse("completed", "", nil)
		}
	}
	if err != nil {
		status, code := classify(err)
		rc.sendError("", openAIErrorType(status), code, "", err.Error())
		rc.c.Close(websocket.StatusInternalError, truncateReason(err.Error()))
		return
	}
	rc.c.Close(websocket.StatusNormalClosure, "session ended")
}

func (rc *rtConn) errorObject(err error) map[string]any {
	status, code := classify(err)
	return map[string]any{"type": openAIErrorType(status), "code": nilIfEmpty(code), "message": err.Error()}
}

// ---------- 客户端事件 ----------

// rtError 是处理客户端事件时要回给客户端的错误。
type rtError struct{ code, param, msg string }

func (e *rtError) Error() string { return e.msg }

func unsupportedEvent(format string, a ...any) error {
	return &rtError{code: "unsupported_event", msg: fmt.Sprintf(format, a...)}
}

func unsupportedParam(param, format string, a ...any) error {
	return &rtError{code: "unsupported_parameter", param: param, msg: fmt.Sprintf(format, a...)}
}

func (rc *rtConn) handle(m rtMsg) {
	if m.typ != websocket.MessageText {
		rc.sendError("", "invalid_request_error", "invalid_event", "", "binary messages are not supported; send JSON events as text messages")
		return
	}
	f, err := decodeFields(m.data)
	if err != nil {
		rc.sendError("", "invalid_request_error", "invalid_json", "", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return
	}
	var typ, evID string
	_, e1 := f.take("type", &typ)
	_, e2 := f.take("event_id", &evID)
	if err = firstErr(e1, e2); err == nil {
		err = rc.dispatch(typ, f)
	}
	if err == nil {
		return
	}
	var re *rtError
	switch {
	case errors.As(err, &re):
	case errors.Is(err, errBadRequest):
		re = &rtError{code: "invalid_value", msg: strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")}
	default: // 打开会话失败、送帧失败之类
		status, code := classify(err)
		rc.sendError(evID, openAIErrorType(status), nilOr(code, "session_error"), "", err.Error())
		return
	}
	rc.sendError(evID, "invalid_request_error", re.code, re.param, re.msg)
}

func (rc *rtConn) dispatch(typ string, f fields) error {
	switch typ {
	case "session.update":
		return rc.sessionUpdate(f)
	case "input_audio_buffer.append":
		return rc.appendAudio(f)
	case "input_audio_buffer.commit":
		return rc.commit(f)
	case "input_audio_buffer.clear":
		return rc.clear(f)
	case "conversation.item.create":
		return rc.createItem(f)
	case "response.create":
		return rc.createResponse(f)
	case "response.cancel":
		return rc.cancelResponse(f)
	case "conversation.item.delete", "conversation.item.truncate":
		return unsupportedEvent("%s is not supported: items already handed to a Vox model cannot be removed from its context", typ)
	case "conversation.item.retrieve":
		return unsupportedEvent("conversation.item.retrieve is not supported: the Vox gateway does not keep a copy of the conversation")
	case "output_audio_buffer.clear":
		return unsupportedEvent("output_audio_buffer.clear only exists for WebRTC/SIP; over WebSocket stop playback locally and send response.cancel")
	case "":
		return &rtError{code: "invalid_event", param: "type", msg: "event type is required"}
	default:
		return unsupportedEvent("event type %q is not supported", typ)
	}
}

func (rc *rtConn) sessionUpdate(f fields) error {
	raw, present := f.takeRaw("session")
	if err := f.rest(); err != nil {
		return err
	}
	if !present {
		return &rtError{code: "missing_required_parameter", param: "session", msg: "session is required"}
	}
	next, err := rc.cfg.apply(raw, rc.model, rc.outFmt != nil)
	if err != nil {
		return err
	}
	if rc.sess != nil {
		switch {
		case next.Instructions != rc.cfg.Instructions:
			return unsupportedParam("session.instructions", "instructions cannot change after the session has started (it starts with the first audio or response.create)")
		case next.Voice != rc.cfg.Voice:
			return unsupportedParam("session.audio.output.voice", "voice cannot change after the session has started")
		case next.Language != rc.cfg.Language:
			return unsupportedParam("session.audio.input.transcription.language", "the transcription language cannot change after the session has started")
		}
	}
	if next.ServerTurns && len(rc.buf) > 0 {
		return unsupportedParam("session.audio.input.turn_detection", "commit or clear the input audio buffer before turning on turn detection")
	}
	rc.cfg = next
	rc.send(map[string]any{"type": "session.updated", "session": rc.sessionObject()})
	return nil
}

// apply 返回应用 session.update 之后的配置；有任何不支持的字段就整个不生效。
func (c rtConfig) apply(raw json.RawMessage, model string, hasAudioOut bool) (rtConfig, error) {
	f, err := decodeFields(raw)
	if err != nil {
		return c, err
	}
	var typ, m string
	_, e1 := f.take("type", &typ)
	_, e2 := f.take("model", &m)
	_, e3 := f.take("instructions", &c.Instructions)
	if err := firstErr(e1, e2, e3); err != nil {
		return c, err
	}
	if typ != "" && typ != "realtime" {
		return c, unsupportedParam("session.type", "session type %q is not supported; only realtime", typ)
	}
	if m != "" && m != model {
		return c, unsupportedParam("session.model", "the model is fixed by the connection URL (%q)", model)
	}
	if raw, ok := f.takeRaw("output_modalities"); ok && string(raw) != "null" {
		if c.Modalities, err = parseModalities(raw, "session.output_modalities", hasAudioOut); err != nil {
			return c, err
		}
	}
	if raw, ok := f.takeRaw("audio"); ok && string(raw) != "null" {
		if err := c.applyAudio(raw); err != nil {
			return c, err
		}
	}
	noTools := "tool calling is not supported"
	if err := firstErr(
		f.rejectUnless("tools", isEmptyArray, noTools),
		f.rejectUnless("tool_choice", isOneOf("auto", "none"), noTools),
		f.rejectUnless("max_output_tokens", isOneOf("inf"), "Vox realtime models cannot cap output length"),
		f.rejectUnless("include", isEmptyArray, "logprobs are not available"),
		f.rejectUnless("truncation", isOneOf("auto"), "context truncation is up to the model"),
	); err != nil {
		return c, asParam(err, "session")
	}
	// tracing 只影响 OpenAI 后台的记录，parallel_tool_calls 没有工具时无意义，都不影响输出。
	f.drop("tracing", "parallel_tool_calls")
	if err := f.rest(); err != nil {
		return c, asParam(err, "session")
	}
	return c, nil
}

func (c *rtConfig) applyAudio(raw json.RawMessage) error {
	a, err := decodeFields(raw)
	if err != nil {
		return err
	}
	if raw, ok := a.takeRaw("input"); ok && string(raw) != "null" {
		in, err := decodeFields(raw)
		if err != nil {
			return err
		}
		if raw, ok := in.takeRaw("format"); ok {
			if err := checkFormat(raw, "session.audio.input.format"); err != nil {
				return err
			}
		}
		if raw, ok := in.takeRaw("transcription"); ok {
			if err := c.applyTranscription(raw); err != nil {
				return err
			}
		}
		if raw, ok := in.takeRaw("turn_detection"); ok {
			if err := c.applyTurns(raw); err != nil {
				return err
			}
		}
		if err := firstErr(
			in.rejectUnless("noise_reduction", func(json.RawMessage) bool { return false }, "noise reduction is not available"),
			in.rest(),
		); err != nil {
			return asParam(err, "session.audio.input")
		}
	}
	if raw, ok := a.takeRaw("output"); ok && string(raw) != "null" {
		out, err := decodeFields(raw)
		if err != nil {
			return err
		}
		if raw, ok := out.takeRaw("format"); ok {
			if err := checkFormat(raw, "session.audio.output.format"); err != nil {
				return err
			}
		}
		if raw, ok := out.takeRaw("voice"); ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &c.Voice); err != nil {
				return unsupportedParam("session.audio.output.voice", "voice must be a voice name string (custom voice objects are not supported)")
			}
		}
		if err := firstErr(
			out.rejectUnless("speed", isJSON("1"), "speech speed is not adjustable"),
			out.rest(),
		); err != nil {
			return asParam(err, "session.audio.output")
		}
	}
	return asParam(a.rest(), "session.audio")
}

func (c *rtConfig) applyTranscription(raw json.RawMessage) error {
	if string(raw) == "null" {
		c.Transcribe, c.TransModel, c.Language = false, "", ""
		return nil
	}
	t, err := decodeFields(raw)
	if err != nil {
		return err
	}
	var model, lang string
	_, e1 := t.take("model", &model)
	_, e2 := t.take("language", &lang)
	if err := firstErr(e1, e2, t.rest()); err != nil {
		// prompt / keywords / delay / languages：识别由 Vox 模型自己做，这些调不了。
		return asParam(err, "session.audio.input.transcription")
	}
	// model 只是「开启识别」的开关：用哪个识别模型由 Vox profile 决定，这里原样回显。
	c.Transcribe, c.TransModel, c.Language = true, model, lang
	return nil
}

func (c *rtConfig) applyTurns(raw json.RawMessage) error {
	if string(raw) == "null" {
		c.ServerTurns = false
		return nil
	}
	t, err := decodeFields(raw)
	if err != nil {
		return err
	}
	var typ string
	if _, err := t.take("type", &typ); err != nil {
		return err
	}
	if typ != "server_vad" && typ != "semantic_vad" {
		return unsupportedParam("session.audio.input.turn_detection.type", "turn_detection type %q is not supported", typ)
	}
	const why = "Vox realtime models segment speech and respond on their own"
	if err := firstErr(
		t.rejectUnless("create_response", isJSON("true"), why),
		t.rejectUnless("interrupt_response", isJSON("true"), why),
	); err != nil {
		return asParam(err, "session.audio.input.turn_detection")
	}
	if err := t.rest(); err != nil {
		return asParam(fmt.Errorf("%w (VAD tuning is not available: %s)", err, why), "session.audio.input.turn_detection")
	}
	c.ServerTurns, c.TurnType = true, typ
	return nil
}

func parseModalities(raw json.RawMessage, param string, hasAudioOut bool) ([]string, error) {
	var mods []string
	if err := json.Unmarshal(raw, &mods); err != nil || len(mods) == 0 {
		return nil, &rtError{code: "invalid_value", param: param, msg: "output_modalities must be [\"audio\"] or [\"text\"]"}
	}
	for _, m := range mods {
		if m != "audio" && m != "text" {
			return nil, &rtError{code: "invalid_value", param: param, msg: fmt.Sprintf("unknown output modality %q", m)}
		}
	}
	if !slices.Contains(mods, "audio") {
		return []string{"text"}, nil
	}
	if !hasAudioOut {
		return nil, unsupportedParam(param, "this model does not produce audio; use [\"text\"]")
	}
	return []string{"audio"}, nil
}

func checkFormat(raw json.RawMessage, param string) error {
	if string(raw) == "null" {
		return nil
	}
	f, err := decodeFields(raw)
	if err != nil {
		return err
	}
	var typ string
	var rate int
	_, e1 := f.take("type", &typ)
	_, e2 := f.take("rate", &rate)
	if err := firstErr(e1, e2, f.rest()); err != nil {
		return asParam(err, param)
	}
	if typ != "" && typ != "audio/pcm" {
		return unsupportedParam(param, "audio format %q is not supported; only audio/pcm (24 kHz PCM16)", typ)
	}
	if rate != 0 && rate != rtRate {
		return unsupportedParam(param, "audio/pcm rate must be 24000")
	}
	return nil
}

func (rc *rtConn) appendAudio(f fields) error {
	var b64 string
	if _, err := f.take("audio", &b64); err != nil {
		return err
	}
	if err := f.rest(); err != nil {
		return err
	}
	if rc.inFmt == nil {
		return unsupportedEvent("model %q does not accept audio input", rc.model)
	}
	pcm, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(pcm)%2 != 0 {
		return &rtError{code: "invalid_value", param: "audio", msg: "audio must be base64-encoded 16-bit PCM"}
	}
	if len(pcm) == 0 {
		return nil
	}
	if !rc.cfg.ServerTurns {
		if len(rc.buf)+rc.pendingBytes+len(pcm) > rtMaxBuffered {
			return &rtError{code: "input_audio_buffer_full", msg: "too much uncommitted audio (limit 5 minutes); commit or clear it"}
		}
		rc.buf = append(rc.buf, pcm...)
		return nil
	}
	if err := rc.start(); err != nil {
		return err
	}
	return rc.sess.Send(rc.sess.Context(), rc.audioFrame(pcm))
}

func (rc *rtConn) commit(f fields) error {
	if err := f.rest(); err != nil {
		return err
	}
	if rc.cfg.ServerTurns {
		return unsupportedEvent("input_audio_buffer.commit needs turn_detection: null; with turn detection on, audio goes to the model as it arrives and the model segments it itself")
	}
	if len(rc.buf) == 0 {
		return &rtError{code: "input_audio_buffer_commit_empty", msg: "the input audio buffer is empty"}
	}
	// 重采样器是有状态的流式转换，按送进模型的顺序过一遍，所以在提交时就转好排进待送队列。
	pcm := rc.buf
	rc.buf = nil
	for off := 0; off < len(pcm); off += rtChunk {
		chunk := pcm[off:min(off+rtChunk, len(pcm))]
		rc.pending = append(rc.pending, rc.audioFrame(chunk))
		rc.pendingBytes += len(chunk)
	}
	item := rc.newItemID()
	if rc.cfg.Transcribe {
		rc.awaitingTrans = append(rc.awaitingTrans, item)
	}
	rc.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": item, "previous_item_id": nilIfEmpty(rc.lastItem)})
	rc.itemAdded(item, userAudioItem(item))
	return nil
}

func (rc *rtConn) clear(f fields) error {
	if err := f.rest(); err != nil {
		return err
	}
	if rc.cfg.ServerTurns {
		return unsupportedEvent("input_audio_buffer.clear needs turn_detection: null; with turn detection on, appended audio has already been sent to the model")
	}
	rc.buf = nil
	rc.send(map[string]any{"type": "input_audio_buffer.cleared"})
	return nil
}

func (rc *rtConn) createItem(f fields) error {
	raw, present := f.takeRaw("item")
	var prev string
	_, e1 := f.take("previous_item_id", &prev)
	if err := firstErr(e1, f.rest()); err != nil {
		return err
	}
	if !present {
		return &rtError{code: "missing_required_parameter", param: "item", msg: "item is required"}
	}
	if prev != "" {
		return unsupportedParam("previous_item_id", "items can only be appended to the end of the conversation")
	}
	frame, wire, err := parseItem(raw)
	if err != nil {
		return err
	}
	id, _ := wire["id"].(string)
	if id == "" {
		id = rc.newItemID()
		wire["id"] = id
	}
	rc.pending = append(rc.pending, frame)
	rc.itemAdded(id, wire)
	return nil
}

// parseItem 把 conversation.item.create 的条目转成要送进模型的帧，并给出回显用的条目对象。
func parseItem(raw json.RawMessage) (contract.Frame, map[string]any, error) {
	it, err := decodeFields(raw)
	if err != nil {
		return contract.Frame{}, nil, err
	}
	var typ, id, role string
	var content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_, e1 := it.take("type", &typ)
	_, e2 := it.take("id", &id)
	_, e3 := it.take("role", &role)
	_, e4 := it.take("content", &content)
	it.drop("object", "status")
	if err := firstErr(e1, e2, e3, e4); err != nil {
		return contract.Frame{}, nil, err
	}
	if typ != "message" {
		return contract.Frame{}, nil, unsupportedParam("item.type", "item type %q is not supported: only message items (tool calls are not supported)", typ)
	}
	if err := it.rest(); err != nil {
		return contract.Frame{}, nil, asParam(err, "item")
	}
	want := map[string]string{contract.RoleUser: "input_text", contract.RoleSystem: "input_text", contract.RoleAssistant: "output_text"}[role]
	if want == "" {
		return contract.Frame{}, nil, &rtError{code: "invalid_value", param: "item.role", msg: fmt.Sprintf("role %q is not supported", role)}
	}
	var texts []string
	for i, p := range content {
		if p.Type != want {
			return contract.Frame{}, nil, unsupportedParam(fmt.Sprintf("item.content[%d].type", i),
				"content type %q is not supported for %s items: only %s (audio and image content are not supported)", p.Type, role, want)
		}
		texts = append(texts, p.Text)
	}
	wire := map[string]any{"id": id, "object": "realtime.item", "type": "message", "role": role, "status": "completed"}
	parts := make([]any, len(texts))
	for i, t := range texts {
		parts[i] = map[string]any{"type": want, "text": t}
	}
	wire["content"] = parts
	if role == contract.RoleUser {
		// 契约里纯文本帧就是「用户说了一句」；Duplex 模型不需要再包一层 message。
		return contract.Text(strings.Join(texts, "")), wire, nil
	}
	m := contract.Message{Role: role, Content: []contract.Part{}}
	for _, t := range texts {
		m.Content = append(m.Content, contract.Part{Type: contract.PartText, Text: t})
	}
	return m.Frame(), wire, nil
}

func (rc *rtConn) createResponse(f fields) error {
	raw, _ := f.takeRaw("response")
	if err := f.rest(); err != nil {
		return err
	}
	mods := rc.cfg.Modalities
	var metadata any
	if raw != nil && string(raw) != "null" {
		p, err := decodeFields(raw)
		if err != nil {
			return err
		}
		if raw, ok := p.takeRaw("output_modalities"); ok && string(raw) != "null" {
			if mods, err = parseModalities(raw, "response.output_modalities", rc.outFmt != nil); err != nil {
				return err
			}
		}
		if _, err := p.take("metadata", &metadata); err != nil {
			return err
		}
		if raw, ok := p.takeRaw("audio"); ok && string(raw) != "null" {
			if err := rc.checkResponseAudio(raw); err != nil {
				return err
			}
		}
		noTools := "tool calling is not supported"
		if err := firstErr(
			p.rejectUnless("conversation", isOneOf("auto"), "out-of-band responses are not supported: every response belongs to the session's conversation"),
			p.rejectUnless("input", isEmptyArray, "out-of-band responses are not supported: add items with conversation.item.create"),
			p.rejectUnless("instructions", func(json.RawMessage) bool { return false }, "per-response instructions cannot be applied to a running Vox session; set session.instructions before the session starts"),
			p.rejectUnless("tools", isEmptyArray, noTools),
			p.rejectUnless("tool_choice", isOneOf("auto", "none"), noTools),
			p.rejectUnless("max_output_tokens", isOneOf("inf"), "Vox realtime models cannot cap output length"),
		); err != nil {
			return asParam(err, "response")
		}
		p.drop("parallel_tool_calls")
		if err := p.rest(); err != nil {
			return asParam(err, "response")
		}
	}
	if rc.resp != nil {
		return &rtError{code: "conversation_already_has_active_response", msg: fmt.Sprintf("conversation already has an active response in progress: %s", rc.resp.id)}
	}
	if err := rc.start(); err != nil {
		return err
	}
	// 先开 response 再送条目：模型的回答可能马上就来，要落进这个 response 而不是另开一个。
	if rc.muted && !rc.turnSignals {
		// 没有 turn_end 可等：新条目还没送进去，此刻已经排在队列里的输出一定属于被取消的那一轮，丢掉再解除。
		// 发过 turn_end 的 driver 保持静音，由被取消那一轮的 turn_end 解除（见 turnEnd）。
		rc.drainOutput()
		rc.muted = false
	}
	rc.openResponse(mods, metadata)
	rc.idle.Reset(rc.firstWait)
	pending := rc.pending
	rc.pending, rc.pendingBytes = nil, 0
	for _, fr := range pending {
		if err := rc.sess.Send(rc.sess.Context(), fr); err != nil {
			return err
		}
	}
	return nil
}

func (rc *rtConn) checkResponseAudio(raw json.RawMessage) error {
	a, err := decodeFields(raw)
	if err != nil {
		return err
	}
	if raw, ok := a.takeRaw("output"); ok && string(raw) != "null" {
		out, err := decodeFields(raw)
		if err != nil {
			return err
		}
		if raw, ok := out.takeRaw("format"); ok {
			if err := checkFormat(raw, "response.audio.output.format"); err != nil {
				return err
			}
		}
		var voice string
		if _, err := out.take("voice", &voice); err != nil {
			return err
		}
		if voice != "" && voice != rc.cfg.Voice {
			return unsupportedParam("response.audio.output.voice", "the voice is fixed for the session; set session.audio.output.voice")
		}
		if err := out.rest(); err != nil {
			return asParam(err, "response.audio.output")
		}
	}
	return asParam(a.rest(), "response.audio")
}

func (rc *rtConn) cancelResponse(f fields) error {
	var id string
	_, e1 := f.take("response_id", &id)
	if err := firstErr(e1, f.rest()); err != nil {
		return err
	}
	if rc.resp == nil || (id != "" && id != rc.resp.id) {
		return &rtError{code: "response_cancel_not_active", msg: "there is no active response to cancel"}
	}
	if err := rc.sess.Send(rc.sess.Context(), contract.Control(contract.CtlInterrupt, nil)); err != nil && !errors.Is(err, queue.ErrClosed) {
		return err
	}
	rc.finishResponse("cancelled", "client_cancelled", nil)
	rc.muted = true
	rc.idle.Reset(rc.idleAfter)
	return nil
}

// start 打开 Vox 会话（只在第一次调用时）。
func (rc *rtConn) start() error {
	if rc.sess != nil {
		return nil
	}
	params := make(map[string]any, len(rc.params)+2)
	for k, v := range rc.params {
		params[k] = v
	}
	if rc.cfg.Voice != "" {
		params["voice"] = rc.cfg.Voice
	}
	if rc.cfg.Language != "" {
		params["source_language"] = rc.cfg.Language
	}
	var raw json.RawMessage
	if len(params) > 0 {
		raw, _ = json.Marshal(params) // 值都来自 JSON 解码
	}
	sess, err := rc.tenant.Open(rc.ctx, engine.OpenOptions{Profile: rc.model, Mode: contract.Duplex, Params: raw})
	if err != nil {
		return err
	}
	rc.sess = sess
	rc.audio = sess.Subscribe(queue.Realtime, rtAudioBuf, contract.KindAudio)
	rc.other = sess.Subscribe(queue.Reliable, rtOtherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	sess.Start()
	if rc.cfg.Instructions != "" {
		return sess.Send(sess.Context(), contract.TextMessage(contract.RoleSystem, rc.cfg.Instructions).Frame())
	}
	return nil
}

// audioFrame 把客户端的 24 kHz PCM16 转成模型要的采样率，装成一帧。
// 重采样器有状态，帧必须按产生的顺序送进模型。
func (rc *rtConn) audioFrame(pcm []byte) contract.Frame {
	conv := rc.inRS.Process(nil, samples(pcm))
	rc.inSeq++
	ts := rc.inTS * 1_000_000 / rtRate
	rc.inTS += uint64(len(pcm) / 2)
	return contract.Frame{Kind: contract.KindAudio, Seq: rc.inSeq, TS: int64(ts), Codec: contract.CodecPCM16, Data: pcmBytes(conv)}
}

// ---------- 模型输出 ----------

func (rc *rtConn) output(f contract.Frame) {
	switch {
	case f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16:
		if rc.quiet() {
			return
		}
		mods := rc.cfg.Modalities
		if rc.resp != nil {
			mods = rc.resp.modalities
		}
		if !slices.Contains(mods, "audio") {
			if rc.resp != nil {
				rc.keepAlive() // 客户端只要文本：音频丢掉，但它说明这一轮还没说完
			}
			return
		}
		rc.ensureResponse()
		pcm := pcmBytes(rc.outRS.Process(nil, samples(f.Data)))
		if len(pcm) == 0 {
			return
		}
		rc.ensurePart()
		rc.respEvent(rc.resp, "response.output_audio.delta", "delta", base64.StdEncoding.EncodeToString(pcm))
	case isTextDelta(f):
		if rc.quiet() || len(f.Data) == 0 {
			return
		}
		rc.ensureResponse()
		rc.textDelta(string(f.Data))
	case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
		var c contract.Caption
		if json.Unmarshal(f.Data, &c) != nil {
			return
		}
		if c.Role == contract.CaptionSource {
			rc.sourceCaption(c)
			return
		}
		if rc.quiet() {
			return
		}
		if rc.resp != nil && rc.resp.caption != "" && rc.resp.caption != c.ID {
			rc.finishResponse("completed", "", nil) // 模型开始说下一句了
		}
		rc.ensureResponse()
		r := rc.resp
		if r.caption == "" {
			r.caption, r.capStart = c.ID, len(r.text)
		}
		if d, ok := strings.CutPrefix(c.Text, r.text[r.capStart:]); ok && d != "" {
			rc.textDelta(d)
		} else {
			rc.ensurePart() // 改写了已出的字：增量没法撤回，定稿全文放进 *.done
		}
		if c.Final {
			r.final, r.finalSet = r.text[:r.capStart]+c.Text, true
		}
	case f.IsControl(contract.CtlTurnEnd):
		te, _ := contract.ParseTurnEnd(f)
		rc.turnEnd(te)
	}
	// 其余（message 帧、ready / error 等控制帧）不是给客户端的输出；错误在会话结束时统一报。
}

// turnEnd 处理 driver 的轮次结束信号。
func (rc *rtConn) turnEnd(t contract.TurnEnd) {
	rc.turnSignals = true
	rc.drainAudio()
	if rc.muted { // 被 response.cancel 掉的那一轮到此说完了，之后的输出属于新的一轮
		rc.muted = false
		if rc.resp == nil { // 已经 response.create 了的话，留着它等第一段输出的计时
			rc.idle.Stop()
		}
		return
	}
	switch t.Reason {
	case contract.TurnLength:
		rc.finishResponse("incomplete", "max_output_tokens", nil)
	case contract.TurnContentFilter:
		rc.finishResponse("incomplete", "content_filter", nil)
	case contract.TurnInterrupted:
		rc.finishResponse("cancelled", "turn_detected", nil)
	case contract.TurnError:
		rc.finishResponse("failed", "", rc.errorObject(turnErr(t)))
	default:
		rc.finishResponse("completed", "", nil)
	}
}

// drainOutput 不阻塞地处理两条订阅里已经排着的帧（静音时就是丢掉）。
func (rc *rtConn) drainOutput() {
	rc.drainAudio()
	for rc.other != nil {
		select {
		case f, ok := <-rc.other.C():
			if !ok {
				return // 订阅关闭由主循环处理（ended）
			}
			rc.output(f)
		default:
			return
		}
	}
}

// drainAudio 不阻塞地把音频订阅里已经排着的帧写出去。
func (rc *rtConn) drainAudio() {
	for rc.audio != nil {
		select {
		case f, ok := <-rc.audio.C():
			if !ok {
				rc.audio = nil
				return
			}
			rc.output(f)
		default:
			return
		}
	}
}

// keepAlive 在模型有输出时顺延「安静就收尾」的兜底计时；driver 发过 turn_end 就不用猜了。
func (rc *rtConn) keepAlive() {
	if rc.turnSignals {
		rc.idle.Stop()
		return
	}
	rc.idle.Reset(rc.idleAfter)
}

// quiet 报告这一帧要不要丢掉（cancel 之后的残余输出），丢的同时顺延静默计时。
func (rc *rtConn) quiet() bool {
	if rc.muted && rc.resp == nil { // 新 response 已经开了的话不动它等第一段输出的计时
		rc.idle.Reset(rc.idleAfter)
	}
	return rc.muted
}

func (rc *rtConn) textDelta(d string) {
	rc.ensurePart()
	rc.resp.text += d
	if rc.resp.audioPart {
		rc.respEvent(rc.resp, "response.output_audio_transcript.delta", "delta", d)
	} else {
		rc.respEvent(rc.resp, "response.output_text.delta", "delta", d)
	}
}

func (rc *rtConn) sourceCaption(c contract.Caption) {
	if !rc.cfg.Transcribe {
		return
	}
	it := rc.srcItems[c.ID]
	if it == nil {
		it = &srcItem{}
		if len(rc.awaitingTrans) > 0 { // 手动模式：认领最早提交、还没有原文的那段音频
			it.id, rc.awaitingTrans = rc.awaitingTrans[0], rc.awaitingTrans[1:]
		} else {
			it.id = rc.newItemID()
			rc.itemAdded(it.id, userAudioItem(it.id))
		}
		rc.srcItems[c.ID] = it
	}
	if d, ok := strings.CutPrefix(c.Text, it.sent); ok && d != "" {
		rc.send(map[string]any{"type": "conversation.item.input_audio_transcription.delta", "item_id": it.id, "content_index": 0, "delta": d})
		it.sent = c.Text
	}
	if c.Final {
		rc.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": it.id, "content_index": 0, "transcript": c.Text})
		delete(rc.srcItems, c.ID)
	}
}

func (rc *rtConn) ensureResponse() {
	if rc.resp == nil {
		rc.openResponse(rc.cfg.Modalities, nil)
	}
	rc.keepAlive()
}

func (rc *rtConn) openResponse(mods []string, metadata any) {
	rc.resp = &rtResponse{id: "resp_" + randID(), modalities: mods, metadata: metadata}
	rc.send(map[string]any{"type": "response.created", "response": rc.responseObject(rc.resp, "in_progress", nil, nil, nil)})
}

// ensurePart 在第一次有输出时开出 assistant 条目和内容片段。
func (rc *rtConn) ensurePart() {
	r := rc.resp
	if r.item != "" {
		return
	}
	r.item = rc.newItemID()
	r.audioPart = slices.Contains(r.modalities, "audio")
	item := map[string]any{"id": r.item, "object": "realtime.item", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}
	rc.send(map[string]any{"type": "response.output_item.added", "response_id": r.id, "output_index": 0, "item": item})
	rc.send(map[string]any{"type": "conversation.item.added", "previous_item_id": nilIfEmpty(rc.lastItem), "item": item})
	rc.lastItem = r.item
	part := map[string]any{"type": "text", "text": ""}
	if r.audioPart {
		part = map[string]any{"type": "audio", "transcript": ""}
	}
	rc.send(map[string]any{"type": "response.content_part.added", "response_id": r.id, "item_id": r.item, "output_index": 0, "content_index": 0, "part": part})
}

// respEvent 发一个挂在 r 的内容片段上的事件。key 为空时不带额外字段。
func (rc *rtConn) respEvent(r *rtResponse, typ, key string, val any) {
	ev := map[string]any{"type": typ, "response_id": r.id, "item_id": r.item, "output_index": 0, "content_index": 0}
	if key != "" {
		ev[key] = val
	}
	rc.send(ev)
}

// finishResponse 收尾当前 response：status 是 completed / cancelled / failed。
func (rc *rtConn) finishResponse(status, reason string, failure map[string]any) {
	r := rc.resp
	if r == nil {
		return
	}
	rc.resp = nil
	rc.idle.Stop()
	var output []any
	if r.item != "" {
		text := r.text
		if r.finalSet {
			text = r.final
		}
		var part, content map[string]any
		if r.audioPart {
			rc.respEvent(r, "response.output_audio.done", "", nil)
			rc.respEvent(r, "response.output_audio_transcript.done", "transcript", text)
			part = map[string]any{"type": "audio", "transcript": text}
			content = map[string]any{"type": "output_audio", "transcript": text}
		} else {
			rc.respEvent(r, "response.output_text.done", "text", text)
			part = map[string]any{"type": "text", "text": text}
			content = map[string]any{"type": "output_text", "text": text}
		}
		rc.respEvent(r, "response.content_part.done", "part", part)
		itemStatus := "completed"
		if status != "completed" {
			itemStatus = "incomplete"
		}
		item := map[string]any{"id": r.item, "object": "realtime.item", "type": "message", "role": "assistant", "status": itemStatus, "content": []any{content}}
		rc.send(map[string]any{"type": "response.output_item.done", "response_id": r.id, "output_index": 0, "item": item})
		rc.send(map[string]any{"type": "conversation.item.done", "item": item})
		output = []any{item}
	}
	var details map[string]any
	if status != "completed" {
		details = map[string]any{"type": status, "reason": nilIfEmpty(reason), "error": failure}
	}
	rc.send(map[string]any{"type": "response.done", "response": rc.responseObject(r, status, details, output, rc.usageDelta())})
}

func (rc *rtConn) responseObject(r *rtResponse, status string, details map[string]any, output []any, usage any) map[string]any {
	if output == nil {
		output = []any{}
	}
	return map[string]any{
		"object": "realtime.response", "id": r.id, "status": status, "status_details": details,
		"output": output, "output_modalities": r.modalities, "metadata": r.metadata, "usage": usage,
		"conversation_id": "conv_" + strings.TrimPrefix(rc.id, "sess_"), "max_output_tokens": "inf",
		"audio": map[string]any{"output": map[string]any{"format": pcmFormatObject(), "voice": nilIfEmpty(rc.cfg.Voice)}},
	}
}

// usageDelta 返回上次 response.done 以来的用量；driver 从没上报过时为 nil。
func (rc *rtConn) usageDelta() any {
	if rc.sess == nil {
		return nil
	}
	u, ok := rc.sess.Usage()
	if !ok {
		return nil
	}
	in, out := u.InputTokens-rc.usedIn, u.OutputTokens-rc.usedOut
	rc.usedIn, rc.usedOut = u.InputTokens, u.OutputTokens
	return map[string]any{"input_tokens": in, "output_tokens": out, "total_tokens": in + out}
}

// ---------- 写事件 ----------

func (rc *rtConn) sessionObject() map[string]any {
	c := rc.cfg
	var trans, turns any
	if c.Transcribe {
		trans = map[string]any{"model": nilIfEmpty(c.TransModel), "language": nilIfEmpty(c.Language)}
	}
	if c.ServerTurns {
		turns = map[string]any{"type": c.TurnType, "create_response": true, "interrupt_response": true}
	}
	return map[string]any{
		"type": "realtime", "object": "realtime.session", "id": rc.id, "model": rc.model,
		"output_modalities": c.Modalities, "instructions": c.Instructions,
		"audio": map[string]any{
			"input":  map[string]any{"format": pcmFormatObject(), "transcription": trans, "turn_detection": turns, "noise_reduction": nil},
			"output": map[string]any{"format": pcmFormatObject(), "voice": nilIfEmpty(c.Voice), "speed": 1.0},
		},
		"tools": []any{}, "tool_choice": "auto", "max_output_tokens": "inf", "truncation": "auto",
		"tracing": nil, "prompt": nil, "include": nil,
	}
}

func pcmFormatObject() map[string]any { return map[string]any{"type": "audio/pcm", "rate": rtRate} }

func userAudioItem(id string) map[string]any {
	return map[string]any{"id": id, "object": "realtime.item", "type": "message", "role": "user", "status": "completed",
		"content": []any{map[string]any{"type": "input_audio", "transcript": nil}}}
}

// itemAdded 发 conversation.item.added + conversation.item.done（条目一次就完整了）。
func (rc *rtConn) itemAdded(id string, item map[string]any) {
	rc.send(map[string]any{"type": "conversation.item.added", "previous_item_id": nilIfEmpty(rc.lastItem), "item": item})
	rc.send(map[string]any{"type": "conversation.item.done", "previous_item_id": nilIfEmpty(rc.lastItem), "item": item})
	rc.lastItem = id
}

func (rc *rtConn) newItemID() string { return "item_" + randID() }

// rtWriter 写服务端事件，两个 Realtime 接口共用。它是连接唯一的写者，只在主 goroutine 里用。
type rtWriter struct {
	c        *websocket.Conn
	id       string // 会话 ID（sess_…），也用来拼 event_id
	evSeq    uint64
	writeErr error
}

func (rc *rtWriter) sendError(clientEventID, typ, code, param, msg string) {
	rc.send(map[string]any{"type": "error", "error": map[string]any{
		"type": typ, "code": nilIfEmpty(code), "message": msg, "param": nilIfEmpty(param), "event_id": nilIfEmpty(clientEventID),
	}})
}

// send 写一个服务端事件，补上 event_id。写失败记在 writeErr，主循环据此退出。
func (rc *rtWriter) send(ev map[string]any) {
	if rc.writeErr != nil {
		return
	}
	rc.evSeq++
	ev["event_id"] = fmt.Sprintf("event_%s_%d", strings.TrimPrefix(rc.id, "sess_"), rc.evSeq)
	b, err := json.Marshal(ev)
	if err != nil {
		rc.writeErr = err
		return
	}
	// 每次写单独限时：卡死的 TCP 连接不该让整条连接永远挂着。
	ctx, cancel := context.WithTimeout(context.Background(), rtWriteTimeout)
	defer cancel()
	rc.writeErr = rc.c.Write(ctx, websocket.MessageText, b)
}

// ---------- 小工具 ----------

// takeRaw 取走一个字段的原始 JSON，区分「没给」和「给了 null」（turn_detection: null 是有意义的）。
func (f fields) takeRaw(key string) (json.RawMessage, bool) {
	b, ok := f[key]
	delete(f, key)
	return b, ok
}

// asParam 把字段解析的 400 错误转成带 param 前缀的 error 事件。
func asParam(err error, prefix string) error {
	if err == nil {
		return nil
	}
	var re *rtError
	if errors.As(err, &re) {
		return err
	}
	return &rtError{code: "unsupported_parameter", param: prefix, msg: fmt.Sprintf("%s: %s", prefix, strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func randID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func samples(b []byte) []int16 {
	s := make([]int16, len(b)/2)
	for i := range s {
		s[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return s
}

func pcmBytes(s []int16) []byte {
	b := make([]byte, 2*len(s))
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

// truncateReason 保证 close reason 不超过 WebSocket 规定的 123 字节。
func truncateReason(s string) string {
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
