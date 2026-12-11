package compatgw

// OpenAI Realtime 转写会话（GA 版）：
//
//	GET /v1/realtime?intent=transcription[&model=<profile>][&params=<url 编码的 JSON>]
//
// 只做语音识别：客户端推音频，服务端推识别结果，没有 response。事件形状对照 openai-python 3.65 的
// types/realtime（RealtimeTranscriptionSessionCreateRequest、conversation.item.input_audio_transcription.*），
// 官方 SDK 用 client.realtime.connect(extra_query={"intent": "transcription"}) 连。
//
// # 用哪个模型
//
// ?model= 给了就用它（session.update 里的 transcription.model 只能不给或和它一样）；没给就用
// session.update 的 audio.input.transcription.model，值是 Vox profile 名。官方客户端习惯在连上后才用
// session.update 选识别模型，所以两种都认。模型定下之前推音频回 error。第一次推音频之后不能再换模型、语种和断句模式
// （Call.Params 打开会话时就定死了）。
//
// 交给 driver 的参数：?params= 里的 JSON 对象，叠上 transcription.language → source_language
// （和 /v1/realtime 一样的名字；dashscope 的识别模型把它当 language 的别名）。
//
// # 断句：两种模式，各要一种调用方式
//
//   - turn_detection = server_vad / semantic_vad：要 profile 能做 Duplex。整条连接一个 Duplex 会话，
//     音频边到边送；模型自己断句，原文字幕（Caption source）每出现一个新句子 ID 就算一次「提交」：
//     发 input_audio_buffer.committed 和用户条目，快照算出增量发 .delta，定稿发 .completed。
//     driver 发的是纯文本增量帧而不是字幕时，增量归到当前条目，turn_end 时定稿。
//   - turn_detection = null（手动）：要 profile 能做 Unary。append 在网关里攒着，commit 时把这一段
//     交给一次新的 Unary 调用（按提交顺序一段一段做），结果整段发一个 .delta 加 .completed。
//
// 默认按 profile 的能力选：能 Duplex 就 server_vad，否则 null；session.created 里如实写出来。
// 客户端选了 profile 做不了的模式回 error。VAD 调参（threshold 等）同 /v1/realtime，回 error。
//
// # 用量
//
// .completed 必须带 usage：driver 报了 token 就给 {type: tokens}；否则给 {type: duration}，
// 秒数取 driver 报的输入音频时长，没报就按送进去的音频算。
//
// # 不支持（回 error 事件）
//
// transcription 的 prompt / keywords / languages / delay、logprobs（include）、降噪、
// 关掉 transcription、VAD 模式下的 commit / clear，以及 response.* / conversation.* 等其他事件。
// 译文字幕（Caption target）不是识别结果，丢弃。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/media/resample"
	"github.com/w23x0/Vox/queue"
)

const txMaxJobs = 16 // 手动模式下排队等识别的段数上限

// txConfig 是 session.update 能改的转写配置。
type txConfig struct {
	Model    string // profile 名，空 = 还没定
	Language string // → params.source_language
	VAD      bool
	TurnType string // server_vad / semantic_vad，原样回显
	TurnsSet bool   // 客户端明确设过 turn_detection；没设过时跟着 profile 的能力走
}

// txConn 是一条转写连接的全部状态。和 rtConn 一样只在主 goroutine 里用（识别段的 worker 只通过 channel 交结果）。
type txConn struct {
	rtWriter
	ctx      context.Context
	tenant   *engine.Tenant
	urlModel string // ?model=，空 = 由 transcription.model 指定
	params   map[string]any
	cfg      txConfig

	caps txCaps // 当前 profile 的能力（cfg.Model 非空时有效）

	lastItem string

	// VAD 模式（Duplex）
	sess        *engine.Session
	other       *hub.Subscription
	inRS        *resample.Resampler
	inSeq, inTS uint64
	items       map[string]*srcItem // 原文字幕 ID → 用户条目
	textItem    *srcItem            // 纯文本增量归属的条目
	sentSecs    float64             // 上次 .completed 以来送进模型的音频秒数
	usedIn      int64
	usedOut     int64
	usedSecs    float64

	// 手动模式（Unary）
	buf     []byte // 24 kHz PCM16
	jobs    chan txJob
	results chan txResult
}

// txCaps 是一个 profile 对转写有用的能力。
type txCaps struct {
	inFmt         *contract.AudioFormat // 一定非 nil
	duplex, unary bool
}

type txJob struct {
	item   string
	pcm    []byte
	params json.RawMessage
}

type txResult struct {
	item  string
	text  string
	usage contract.Usage
	used  bool    // driver 报过用量
	secs  float64 // 这一段音频的时长
	err   error
}

func (s *server) transcription(w http.ResponseWriter, r *http.Request) {
	t, err := s.resolve(r)
	if err != nil {
		status, code := classify(err)
		writeOpenAIError(w, status, code, err.Error())
		return
	}
	q := r.URL.Query()
	if q.Has("call_id") {
		writeOpenAIError(w, http.StatusBadRequest, "unsupported_parameter", "joining a call (call_id) is not supported: Vox has no SIP/WebRTC call sessions")
		return
	}
	params := map[string]any{}
	if p := q.Get("params"); p != "" {
		if err := json.Unmarshal([]byte(p), &params); err != nil || params == nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_value", "params must be a JSON object")
			return
		}
	}
	tc := &txConn{tenant: t, urlModel: q.Get("model"), params: params, items: map[string]*srcItem{}, cfg: txConfig{TurnType: "server_vad"}}
	if tc.urlModel != "" {
		caps, err := probeModel(t, tc.urlModel)
		if err != nil {
			var re *rtError
			if errors.As(err, &re) && re.code == "model_not_found" {
				writeOpenAIError(w, http.StatusNotFound, re.code, re.msg)
			} else {
				writeOpenAIError(w, http.StatusBadRequest, "unsupported_model", err.Error())
			}
			return
		}
		tc.cfg.Model, tc.caps, tc.cfg.VAD = tc.urlModel, caps, caps.duplex
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.origins, Subprotocols: []string{rtSubprotocol}})
	if err != nil {
		return // Accept 已经写了响应
	}
	c.SetReadLimit(rtReadLimit)
	defer c.CloseNow()
	tc.rtWriter = rtWriter{c: c, id: "sess_" + randID()}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	tc.run(ctx)
}

// findProfile 在租户里找 profile，返回它声明的能力（没声明时为 nil）。
func findProfile(t *engine.Tenant, name string) (spec *contract.Spec, ok bool) {
	for _, p := range t.Profiles() {
		if p.Name == name {
			return p.Spec, true
		}
	}
	return nil, false
}

// probeModel 检查 profile 能不能做转写，返回它的能力。
func probeModel(t *engine.Tenant, name string) (txCaps, error) {
	spec, ok := findProfile(t, name)
	if !ok {
		return txCaps{}, &rtError{code: "model_not_found", param: "session.audio.input.transcription.model", msg: fmt.Sprintf("%v: %q", engine.ErrUnknownProfile, name)}
	}
	in, err := rtAudioFormat(spec, false)
	if err == nil && in == nil {
		err = fmt.Errorf("model %q does not accept audio input", name)
	}
	if err != nil {
		return txCaps{}, &rtError{code: "unsupported_model", param: "session.audio.input.transcription.model", msg: err.Error()}
	}
	duplex, unary := true, true // 没声明能力：两种都试，做不了时打开会话会报错
	if spec != nil {
		duplex, unary = slices.Contains(spec.Modes, contract.Duplex), slices.Contains(spec.Modes, contract.Unary)
	}
	if !duplex && !unary {
		return txCaps{}, &rtError{code: "unsupported_model", param: "session.audio.input.transcription.model", msg: fmt.Sprintf("model %q supports neither duplex nor unary calls", name)}
	}
	return txCaps{inFmt: in, duplex: duplex, unary: unary}, nil
}

// started：已经有音频交给模型或排进识别队列，模型、语种、断句模式定死了。
func (tc *txConn) started() bool { return tc.sess != nil || tc.jobs != nil }

func (tc *txConn) run(ctx context.Context) {
	tc.ctx = ctx
	msgs := make(chan rtMsg)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(msgs)
		for {
			typ, data, err := tc.c.Read(context.Background()) // 同 rtConn.run：退出靠连接关闭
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
		if tc.sess != nil {
			tc.sess.Cancel()
		}
	}()

	tc.send(map[string]any{"type": "session.created", "session": tc.sessionObject()})
	for tc.writeErr == nil {
		var oc <-chan contract.Frame
		if tc.other != nil {
			oc = tc.other.C()
		}
		select {
		case m, ok := <-msgs:
			if !ok {
				return
			}
			tc.handle(m)
		case f, ok := <-oc:
			if !ok {
				tc.ended()
				return
			}
			tc.output(f)
		case res := <-tc.results:
			tc.result(res)
		}
	}
}

// ended 在 Duplex 会话输出关闭时调用（模型返回、出错，或订阅跟不上被踢）。
func (tc *txConn) ended() {
	slow := errors.Is(tc.other.Err(), hub.ErrSlowConsumer)
	tc.sess.Cancel()
	<-tc.sess.Done()
	err := tc.sess.Err()
	if slow {
		err = errors.New("client fell behind: the transcription connection could not keep up with model output")
	}
	if err != nil {
		tc.failOpen(err)
		status, code := classify(err)
		tc.sendError("", openAIErrorType(status), code, "", err.Error())
		tc.c.Close(websocket.StatusInternalError, truncateReason(err.Error()))
		return
	}
	tc.c.Close(websocket.StatusNormalClosure, "session ended")
}

// ---------- 客户端事件 ----------

func (tc *txConn) handle(m rtMsg) {
	if m.typ != websocket.MessageText {
		tc.sendError("", "invalid_request_error", "invalid_event", "", "binary messages are not supported; send JSON events as text messages")
		return
	}
	f, err := decodeFields(m.data)
	if err != nil {
		tc.sendError("", "invalid_request_error", "invalid_json", "", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return
	}
	var typ, evID string
	_, e1 := f.take("type", &typ)
	_, e2 := f.take("event_id", &evID)
	if err = firstErr(e1, e2); err == nil {
		err = tc.dispatch(typ, f)
	}
	if err == nil {
		return
	}
	var re *rtError
	switch {
	case errors.As(err, &re):
	case errors.Is(err, errBadRequest):
		re = &rtError{code: "invalid_value", msg: strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")}
	default:
		status, code := classify(err)
		tc.sendError(evID, openAIErrorType(status), nilOr(code, "session_error"), "", err.Error())
		return
	}
	tc.sendError(evID, "invalid_request_error", re.code, re.param, re.msg)
}

func (tc *txConn) dispatch(typ string, f fields) error {
	switch typ {
	case "session.update":
		return tc.sessionUpdate(f)
	case "input_audio_buffer.append":
		return tc.appendAudio(f)
	case "input_audio_buffer.commit":
		return tc.commit(f)
	case "input_audio_buffer.clear":
		return tc.clear(f)
	case "":
		return &rtError{code: "invalid_event", param: "type", msg: "event type is required"}
	default:
		return unsupportedEvent("event type %q is not supported in a transcription session (only session.update and input_audio_buffer.*)", typ)
	}
}

func (tc *txConn) sessionUpdate(f fields) error {
	raw, present := f.takeRaw("session")
	if err := f.rest(); err != nil {
		return err
	}
	if !present {
		return &rtError{code: "missing_required_parameter", param: "session", msg: "session is required"}
	}
	next, err := tc.cfg.apply(raw, tc.urlModel)
	if err != nil {
		return err
	}
	if tc.started() {
		switch {
		case next.Model != tc.cfg.Model:
			return unsupportedParam("session.audio.input.transcription.model", "the model cannot change after audio has been sent")
		case next.Language != tc.cfg.Language:
			return unsupportedParam("session.audio.input.transcription.language", "the language cannot change after audio has been sent")
		case next.VAD != tc.cfg.VAD:
			return unsupportedParam("session.audio.input.turn_detection", "turn detection cannot be switched after audio has been sent")
		}
	}
	if next.VAD && len(tc.buf) > 0 {
		return unsupportedParam("session.audio.input.turn_detection", "commit or clear the input audio buffer before turning on turn detection")
	}
	// 任何一项不通过，整个 update 不生效。
	caps := tc.caps
	if next.Model != tc.cfg.Model {
		if caps, err = probeModel(tc.tenant, next.Model); err != nil {
			return err
		}
	}
	if next.Model != "" {
		if !next.TurnsSet {
			next.VAD = caps.duplex // 没明确设过断句：跟着 profile 的能力走
		}
		switch {
		case next.VAD && !caps.duplex:
			return unsupportedParam("session.audio.input.turn_detection", "model %q only does whole-clip recognition; set turn_detection to null and commit the audio yourself", next.Model)
		case !next.VAD && !caps.unary:
			return unsupportedParam("session.audio.input.turn_detection", "model %q only does streaming recognition; use server_vad", next.Model)
		}
	}
	tc.cfg, tc.caps = next, caps
	tc.send(map[string]any{"type": "session.updated", "session": tc.sessionObject()})
	return nil
}

// apply 返回应用 session.update 之后的配置；有任何不支持的字段就整个不生效。
func (c txConfig) apply(raw json.RawMessage, urlModel string) (txConfig, error) {
	f, err := decodeFields(raw)
	if err != nil {
		return c, err
	}
	var typ string
	if _, err := f.take("type", &typ); err != nil {
		return c, err
	}
	if typ != "" && typ != "transcription" {
		return c, unsupportedParam("session.type", "this is a transcription session (intent=transcription); session.type must be \"transcription\", not %q", typ)
	}
	if raw, ok := f.takeRaw("audio"); ok && string(raw) != "null" {
		a, err := decodeFields(raw)
		if err != nil {
			return c, err
		}
		if raw, ok := a.takeRaw("input"); ok && string(raw) != "null" {
			if err := c.applyInput(raw, urlModel); err != nil {
				return c, err
			}
		}
		if err := a.rest(); err != nil {
			return c, asParam(err, "session.audio")
		}
	}
	if err := firstErr(
		f.rejectUnless("include", isEmptyArray, "logprobs are not available"),
		f.rest(),
	); err != nil {
		return c, asParam(err, "session")
	}
	return c, nil
}

func (c *txConfig) applyInput(raw json.RawMessage, urlModel string) error {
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
		if string(raw) == "null" {
			return unsupportedParam("session.audio.input.transcription", "transcription cannot be turned off in a transcription session")
		}
		t, err := decodeFields(raw)
		if err != nil {
			return err
		}
		var model, lang string
		_, e1 := t.take("model", &model)
		_, e2 := t.take("language", &lang)
		const why = "the Vox model does the recognition and takes no such hints"
		if err := firstErr(e1, e2,
			t.rejectUnless("prompt", isJSON(`""`), why),
			t.rejectUnless("keywords", isEmptyArray, why),
			t.rejectUnless("languages", isEmptyArray, why+" (use language)"),
			t.rejectUnless("delay", func(json.RawMessage) bool { return false }, "the transcription delay is up to the Vox model"),
			t.rest(),
		); err != nil {
			return asParam(err, "session.audio.input.transcription")
		}
		switch {
		case urlModel != "" && model != "" && model != urlModel:
			return unsupportedParam("session.audio.input.transcription.model", "the model is fixed by the connection URL (%q)", urlModel)
		case urlModel == "" && model != "":
			c.Model = model
		}
		c.Language = lang
	}
	if raw, ok := in.takeRaw("turn_detection"); ok {
		var t rtConfig
		if err := t.applyTurns(raw); err != nil {
			return err
		}
		c.VAD, c.TurnsSet = t.ServerTurns, true
		if t.ServerTurns {
			c.TurnType = t.TurnType
		}
	}
	if err := firstErr(
		in.rejectUnless("noise_reduction", func(json.RawMessage) bool { return false }, "noise reduction is not available"),
		in.rest(),
	); err != nil {
		return asParam(err, "session.audio.input")
	}
	return nil
}

func (tc *txConn) appendAudio(f fields) error {
	var b64 string
	if _, err := f.take("audio", &b64); err != nil {
		return err
	}
	if err := f.rest(); err != nil {
		return err
	}
	if tc.cfg.Model == "" {
		return &rtError{code: "missing_model", param: "session.audio.input.transcription.model",
			msg: "no transcription model yet: set session.audio.input.transcription.model to a Vox profile name (or connect with ?model=)"}
	}
	pcm, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(pcm)%2 != 0 {
		return &rtError{code: "invalid_value", param: "audio", msg: "audio must be base64-encoded 16-bit PCM"}
	}
	if len(pcm) == 0 {
		return nil
	}
	if !tc.cfg.VAD {
		if len(tc.buf)+len(pcm) > rtMaxBuffered {
			return &rtError{code: "input_audio_buffer_full", msg: "too much uncommitted audio (limit 5 minutes); commit or clear it"}
		}
		tc.buf = append(tc.buf, pcm...)
		return nil
	}
	if err := tc.start(); err != nil {
		return err
	}
	tc.sentSecs += float64(len(pcm)/2) / rtRate
	conv := tc.inRS.Process(nil, samples(pcm))
	tc.inSeq++
	ts := tc.inTS * 1_000_000 / rtRate
	tc.inTS += uint64(len(pcm) / 2)
	return tc.sess.Send(tc.sess.Context(), contract.Frame{Kind: contract.KindAudio, Seq: tc.inSeq, TS: int64(ts), Codec: contract.CodecPCM16, Data: pcmBytes(conv)})
}

func (tc *txConn) commit(f fields) error {
	if err := f.rest(); err != nil {
		return err
	}
	if tc.cfg.VAD {
		return unsupportedEvent("input_audio_buffer.commit needs turn_detection: null; with turn detection on, audio goes to the model as it arrives and the model segments it itself")
	}
	if len(tc.buf) == 0 {
		return &rtError{code: "input_audio_buffer_commit_empty", msg: "the input audio buffer is empty"}
	}
	if tc.jobs == nil {
		tc.jobs = make(chan txJob, txMaxJobs)
		tc.results = make(chan txResult, txMaxJobs)
		go tc.worker(tc.ctx, tc.cfg.Model, tc.caps.inFmt.Rate, tc.jobs, tc.results)
	}
	item := "item_" + randID()
	select {
	case tc.jobs <- txJob{item: item, pcm: tc.buf, params: tc.callParams()}:
	default:
		return &rtError{code: "too_many_pending_transcriptions", msg: fmt.Sprintf("%d committed segments are still being transcribed; wait for their results", txMaxJobs)}
	}
	tc.buf = nil
	tc.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": item, "previous_item_id": nilIfEmpty(tc.lastItem)})
	tc.itemAdded(item)
	return nil
}

func (tc *txConn) clear(f fields) error {
	if err := f.rest(); err != nil {
		return err
	}
	if tc.cfg.VAD {
		return unsupportedEvent("input_audio_buffer.clear needs turn_detection: null; with turn detection on, appended audio has already been sent to the model")
	}
	tc.buf = nil
	tc.send(map[string]any{"type": "input_audio_buffer.cleared"})
	return nil
}

func (tc *txConn) callParams() json.RawMessage {
	params := make(map[string]any, len(tc.params)+1)
	for k, v := range tc.params {
		params[k] = v
	}
	if tc.cfg.Language != "" {
		params["source_language"] = tc.cfg.Language
	}
	if len(params) == 0 {
		return nil
	}
	raw, _ := json.Marshal(params) // 值都来自 JSON 解码
	return raw
}

// start 打开 VAD 模式的 Duplex 会话（只在第一次调用时）。
func (tc *txConn) start() error {
	if tc.sess != nil {
		return nil
	}
	sess, err := tc.tenant.Open(tc.ctx, engine.OpenOptions{Profile: tc.cfg.Model, Mode: contract.Duplex, Params: tc.callParams()})
	if err != nil {
		return err
	}
	tc.sess = sess
	tc.inRS, _ = resample.New(rtRate, tc.caps.inFmt.Rate, 1) // rtAudioFormat 保证采样率是正数
	tc.other = sess.Subscribe(queue.Reliable, rtOtherBuf, contract.KindText, contract.KindControl)
	sess.Start()
	return nil
}

// worker 按提交顺序一段一段做 Unary 识别。它不碰 txConn，只通过 channel 交结果。
func (tc *txConn) worker(ctx context.Context, model string, rate int, jobs <-chan txJob, results chan<- txResult) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-jobs:
			res := transcribeClip(ctx, tc.tenant, model, rtRate, rate, j)
			select {
			case results <- res:
			case <-ctx.Done():
				return
			}
		}
	}
}

// transcribeClip 用一次 Unary 调用识别一段 from Hz 的单声道 PCM16 音频，重采样到模型要的 to Hz 送进去。
// 转写会话的手动模式（from = 24 kHz）和 /v1/audio/transcriptions（from = 上传文件的采样率）共用。
func transcribeClip(ctx context.Context, t *engine.Tenant, model string, from, to int, j txJob) txResult {
	res := txResult{item: j.item, secs: float64(len(j.pcm)/2) / float64(from)}
	rs, err := resample.New(from, to, 1)
	if err != nil {
		res.err = fmt.Errorf("%w: %v", contract.ErrBadInput, err)
		return res
	}
	sess, err := t.Open(ctx, engine.OpenOptions{Profile: model, Mode: contract.Unary, Params: j.params})
	if err != nil {
		res.err = err
		return res
	}
	defer sess.Cancel()
	sub := sess.Subscribe(queue.Reliable, rtOtherBuf, contract.KindText, contract.KindControl)
	sess.Start()
	chunkLen := from / 10 * 2 // 100 ms 一帧
	var seq, ts uint64
	for off := 0; off < len(j.pcm) && err == nil; off += chunkLen {
		chunk := j.pcm[off:min(off+chunkLen, len(j.pcm))]
		seq++
		f := contract.Frame{Kind: contract.KindAudio, Seq: seq, TS: int64(ts * 1_000_000 / uint64(from)), Codec: contract.CodecPCM16, Data: pcmBytes(rs.Process(nil, samples(chunk)))}
		ts += uint64(len(chunk) / 2)
		err = sess.Send(sess.Context(), f)
	}
	if err == nil {
		sess.CloseInput()
	}
	var text, captions strings.Builder
	for f := range sub.C() {
		switch {
		case isTextDelta(f):
			text.Write(f.Data)
		case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
			var c contract.Caption
			if json.Unmarshal(f.Data, &c) == nil && c.Role == contract.CaptionSource && c.Final {
				captions.WriteString(c.Text)
			}
		case f.IsControl(contract.CtlTurnEnd):
			if te, _ := contract.ParseTurnEnd(f); te.Reason == contract.TurnError && res.err == nil {
				res.err = turnErr(te)
			}
		}
	}
	<-sess.Done()
	if e := sess.Err(); e != nil && res.err == nil {
		res.err = e
	}
	if errors.Is(sub.Err(), hub.ErrSlowConsumer) && res.err == nil {
		res.err = errors.New("transcription output overflowed")
	}
	if res.err == nil && err != nil {
		res.err = err
	}
	res.text = text.String()
	if res.text == "" {
		res.text = captions.String() // 只发字幕不发纯文本的 driver
	}
	res.usage, res.used = sess.Usage()
	return res
}

// ---------- 模型输出 ----------

// result 处理手动模式一段识别的结果。
func (tc *txConn) result(r txResult) {
	if r.err != nil {
		tc.failed(r.item, r.err)
		return
	}
	if r.text != "" {
		tc.send(map[string]any{"type": "conversation.item.input_audio_transcription.delta", "item_id": r.item, "content_index": 0, "delta": r.text})
	}
	u := r.usage
	if !r.used {
		u = contract.Usage{}
	}
	tc.completed(r.item, r.text, usageObject(u, r.secs))
}

// output 处理 VAD 模式 Duplex 会话的输出。
func (tc *txConn) output(f contract.Frame) {
	switch {
	case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
		var c contract.Caption
		if json.Unmarshal(f.Data, &c) != nil || c.Role != contract.CaptionSource {
			return // 译文字幕不是识别结果
		}
		it := tc.items[c.ID]
		if it == nil {
			it = tc.newItem()
			tc.items[c.ID] = it
		}
		tc.delta(it, c.Text)
		if c.Final {
			delete(tc.items, c.ID)
			tc.completed(it.id, c.Text, tc.duplexUsage())
		}
	case isTextDelta(f):
		if len(f.Data) == 0 {
			return
		}
		if tc.textItem == nil {
			tc.textItem = tc.newItem()
		}
		tc.delta(tc.textItem, tc.textItem.sent+string(f.Data))
	case f.IsControl(contract.CtlTurnEnd):
		te, _ := contract.ParseTurnEnd(f)
		if te.Reason == contract.TurnError {
			err := turnErr(te)
			if !tc.failOpen(err) {
				status, code := classify(err)
				tc.sendError("", openAIErrorType(status), code, "", err.Error())
			}
			return
		}
		if it := tc.textItem; it != nil {
			tc.textItem = nil
			tc.completed(it.id, it.sent, tc.duplexUsage())
		}
	}
}

// newItem 为模型断出的一句话开一个用户条目：等同于 OpenAI 的服务端 VAD 提交了一段音频。
func (tc *txConn) newItem() *srcItem {
	it := &srcItem{id: "item_" + randID()}
	tc.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": it.id, "previous_item_id": nilIfEmpty(tc.lastItem)})
	tc.itemAdded(it.id)
	return it
}

// delta 按快照算增量。模型改写了已经发出的字时增量没法撤回，这一句不再发增量，.completed 里给定稿全文。
func (tc *txConn) delta(it *srcItem, snapshot string) {
	if d, ok := strings.CutPrefix(snapshot, it.sent); ok && d != "" {
		tc.send(map[string]any{"type": "conversation.item.input_audio_transcription.delta", "item_id": it.id, "content_index": 0, "delta": d})
		it.sent = snapshot
	}
}

// failOpen 把还没定稿的条目都标成识别失败；没有这样的条目时返回 false。
func (tc *txConn) failOpen(err error) bool {
	found := false
	for id, it := range tc.items {
		tc.failed(it.id, err)
		delete(tc.items, id)
		found = true
	}
	if tc.textItem != nil {
		tc.failed(tc.textItem.id, err)
		tc.textItem = nil
		found = true
	}
	return found
}

func (tc *txConn) completed(item, text string, usage map[string]any) {
	tc.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": item, "content_index": 0, "transcript": text, "usage": usage})
}

func (tc *txConn) failed(item string, err error) {
	status, code := classify(err)
	tc.send(map[string]any{"type": "conversation.item.input_audio_transcription.failed", "item_id": item, "content_index": 0,
		"error": map[string]any{"type": openAIErrorType(status), "code": nilIfEmpty(code), "message": err.Error(), "param": nil}})
}

// duplexUsage 返回上次 .completed 以来的用量。
func (tc *txConn) duplexUsage() map[string]any {
	secs := tc.sentSecs
	tc.sentSecs = 0
	u, ok := tc.sess.Usage()
	if !ok {
		return usageObject(contract.Usage{}, secs)
	}
	d := contract.Usage{InputTokens: u.InputTokens - tc.usedIn, OutputTokens: u.OutputTokens - tc.usedOut, InputAudioSeconds: u.InputAudioSeconds - tc.usedSecs}
	tc.usedIn, tc.usedOut, tc.usedSecs = u.InputTokens, u.OutputTokens, u.InputAudioSeconds
	return usageObject(d, secs)
}

// usageObject 生成 .completed 的 usage：有 token 按 token，否则按时长（driver 报的优先，没有就用送进去的音频长度）。
func usageObject(u contract.Usage, secs float64) map[string]any {
	if u.InputTokens > 0 || u.OutputTokens > 0 {
		o := map[string]any{"type": "tokens", "input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "total_tokens": u.InputTokens + u.OutputTokens}
		if u.InputAudioTokens > 0 {
			o["input_token_details"] = map[string]any{"audio_tokens": u.InputAudioTokens, "text_tokens": u.InputTokens - u.InputAudioTokens}
		}
		return o
	}
	if u.InputAudioSeconds > 0 {
		secs = u.InputAudioSeconds
	}
	return map[string]any{"type": "duration", "seconds": secs}
}

// ---------- 写事件 ----------

func (tc *txConn) sessionObject() map[string]any {
	var turns any
	if tc.cfg.VAD {
		turns = map[string]any{"type": tc.cfg.TurnType, "create_response": true, "interrupt_response": true}
	}
	return map[string]any{
		"type": "transcription", "object": "realtime.transcription_session", "id": tc.id,
		"audio": map[string]any{"input": map[string]any{
			"format":         pcmFormatObject(),
			"transcription":  map[string]any{"model": nilIfEmpty(tc.cfg.Model), "language": nilIfEmpty(tc.cfg.Language)},
			"turn_detection": turns, "noise_reduction": nil,
		}},
		"include": nil,
	}
}

func (tc *txConn) itemAdded(id string) {
	item := userAudioItem(id)
	tc.send(map[string]any{"type": "conversation.item.added", "previous_item_id": nilIfEmpty(tc.lastItem), "item": item})
	tc.send(map[string]any{"type": "conversation.item.done", "previous_item_id": nilIfEmpty(tc.lastItem), "item": item})
	tc.lastItem = id
}
