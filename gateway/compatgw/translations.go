package compatgw

// OpenAI Realtime Translation WebSocket：
//
//	GET /v1/realtime/translations?model=<profile>[&params=<url 编码的 JSON>]
//
// 连续翻译：客户端一直推音频，服务端一直推译音和译文（可选原文），没有 response、条目、断句这些概念。
// 和 livetranslate 的形状几乎一一对应，比套 /v1/realtime 的对话格式更贴切。
// 事件对照 openai-python 3.65 的 types/realtime/realtime_translation_*（客户端 connect 在
// client.realtime.translations）与 openai-node 7.71 的 realtime/translations/ws（OpenAIRealtimeTranslationWS）。
//
// # 支持的事件
//
//	客户端 → 服务端
//	  session.update                      audio.output.language → driver 参数 target_language；
//	                                      audio.input.transcription（{model} 开 / null 关）→ 是否推原文
//	  session.input_audio_buffer.append   24 kHz PCM16 单声道，按模型要的采样率重采样后送进模型
//	  session.close                       输入结束；等模型把剩下的译文说完，回 session.closed 后正常关闭
//	服务端 → 客户端
//	  session.created / session.updated   会话配置（type: translation）
//	  session.output_audio.delta          译音（24 kHz PCM16，带 sample_rate / channels / format）
//	  session.output_transcript.delta     译文增量（driver 的纯文本增量帧、Caption target 快照算出的增量）
//	  session.input_transcript.delta      原文增量（Caption source；开了 transcription 才推）
//	  session.closed                      session.close 之后，模型输出全部送完
//	  error                               不支持的事件 / 参数、上游错误
//
// 其余事件（包括 /v1/realtime 的 response.*、conversation.* 等）一律回 error（code unsupported_event），不悄悄忽略。
// 不支持的参数：audio.input.noise_reduction（降噪）回 error。
//
// # 会话与参数
//
// 和 /v1/realtime 一样，Vox 会话推迟到第一段音频才打开（Call.Params 打开时定死，客户端惯例先 session.update）；
// 打开之后再改目标语种回 error。原文语种 OpenAI 的接口里没有，要指定就走 ?params={"source_language":"zh"}。
// 鉴权同 /v1/realtime：Bearer / x-api-key，浏览器用子协议 openai-insecure-api-key.<令牌>。
//
// # 增量只追加
//
// OpenAI 的 transcript delta 是「只追加」的片段。driver 的字幕快照如果改写了已经发出的字（qwen3.5 的 text+stash），
// 增量没法撤回：这一句后续不再发增量（和 /v1/realtime 一样，只是这里没有 *.done 能补定稿全文）。
// qwen3.8 livetranslate 只追加，不受影响。
//
// # 结束信号
//
// 翻译接口没有 response，driver 的 turn_end 只看 error：某一段翻译失败而会话还在时回一个 error 事件。
// session.expires_at 回 0：Vox 会话不会过期。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/media/resample"
	"github.com/w23x0/Vox/queue"
)

// trConn 是一条翻译连接的全部状态。和 rtConn 一样只在主 goroutine 里用。
type trConn struct {
	rtWriter
	ctx    context.Context
	tenant *engine.Tenant
	model  string
	inFmt  *contract.AudioFormat // 一定非 nil（acceptWS 检查过）
	outFmt *contract.AudioFormat // nil = 模型不出音频
	params map[string]any

	language   string // 目标语种，空 = 模型默认
	transcribe bool
	transModel string // 原样回显

	sess         *engine.Session
	audio, other *hub.Subscription
	inRS, outRS  *resample.Resampler
	inSeq, inTS  uint64
	closing      bool              // 收到 session.close
	sent         map[string]string // 字幕 ID → 已经作为增量发出去的文本
	stalled      map[string]bool   // 字幕 ID → 改写过已出的字，不再发增量
}

func (s *server) translations(w http.ResponseWriter, r *http.Request) {
	st, ok := s.acceptWS(w, r, true)
	if !ok {
		return
	}
	defer st.c.CloseNow()
	tc := &trConn{
		rtWriter: rtWriter{c: st.c, id: "sess_" + randID()},
		tenant:   st.tenant, model: st.model, inFmt: st.inFmt, outFmt: st.outFmt, params: st.params,
		sent: map[string]string{}, stalled: map[string]bool{},
	}
	tc.inRS, _ = resample.New(rtRate, st.inFmt.Rate, 1)
	if st.outFmt != nil {
		tc.outRS, _ = resample.New(st.outFmt.Rate, rtRate, 1)
	}
	tc.run(r.Context())
}

func (tc *trConn) run(ctx context.Context) {
	tc.ctx = ctx
	msgs := make(chan rtMsg)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(msgs)
		for {
			typ, data, err := tc.c.Read(context.Background()) // 理由同 rtConn.run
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
		var ac, oc <-chan contract.Frame
		if tc.audio != nil {
			ac = tc.audio.C()
		}
		if tc.other != nil {
			oc = tc.other.C()
		}
		select {
		case m, ok := <-msgs:
			if !ok {
				return // 客户端走了；defer 取消会话
			}
			if done := tc.handle(m); done {
				return
			}
		case f, ok := <-ac:
			if !ok {
				tc.audio = nil
				continue
			}
			tc.output(f)
		case f, ok := <-oc:
			if !ok {
				tc.ended()
				return
			}
			tc.output(f)
		}
	}
}

// ended 在会话输出关闭时调用：模型返回（session.close 之后的正常结束）、出错，或本连接跟不上被踢。
func (tc *trConn) ended() {
	slow := errors.Is(tc.other.Err(), hub.ErrSlowConsumer)
	tc.sess.Cancel()
	<-tc.sess.Done()
	tc.drainAudio()
	err := tc.sess.Err()
	if slow {
		err = errors.New("client fell behind: the translation connection could not keep up with model output")
	}
	if err == nil && !tc.closing {
		err = errors.New("the model ended the translation session")
	}
	if err != nil {
		status, code := classify(err)
		tc.sendError("", openAIErrorType(status), code, "", err.Error())
		tc.c.Close(websocket.StatusInternalError, truncateReason(err.Error()))
		return
	}
	tc.send(map[string]any{"type": "session.closed"})
	tc.c.Close(websocket.StatusNormalClosure, "session closed")
}

// handle 处理一条客户端消息；返回 true 表示连接该结束了（没开过会话时的 session.close）。
func (tc *trConn) handle(m rtMsg) (done bool) {
	if m.typ != websocket.MessageText {
		tc.sendError("", "invalid_request_error", "invalid_event", "", "binary messages are not supported; send JSON events as text messages")
		return false
	}
	f, err := decodeFields(m.data)
	if err != nil {
		tc.sendError("", "invalid_request_error", "invalid_json", "", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return false
	}
	var typ, evID string
	_, e1 := f.take("type", &typ)
	_, e2 := f.take("event_id", &evID)
	if err = firstErr(e1, e2); err == nil {
		done, err = tc.dispatch(typ, f)
	}
	if err == nil {
		return done
	}
	var re *rtError
	switch {
	case errors.As(err, &re):
	case errors.Is(err, errBadRequest):
		re = &rtError{code: "invalid_value", msg: strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")}
	default: // 打开会话失败、送帧失败之类
		status, code := classify(err)
		tc.sendError(evID, openAIErrorType(status), nilOr(code, "session_error"), "", err.Error())
		return false
	}
	tc.sendError(evID, "invalid_request_error", re.code, re.param, re.msg)
	return false
}

func (tc *trConn) dispatch(typ string, f fields) (bool, error) {
	switch typ {
	case "session.update":
		return false, tc.sessionUpdate(f)
	case "session.input_audio_buffer.append":
		return false, tc.appendAudio(f)
	case "session.close":
		return tc.close(f)
	case "":
		return false, &rtError{code: "invalid_event", param: "type", msg: "event type is required"}
	default:
		return false, unsupportedEvent("event type %q is not supported by translation sessions (supported: session.update, session.input_audio_buffer.append, session.close)", typ)
	}
}

func (tc *trConn) sessionUpdate(f fields) error {
	raw, present := f.takeRaw("session")
	if err := f.rest(); err != nil {
		return err
	}
	if !present || string(raw) == "null" {
		return &rtError{code: "missing_required_parameter", param: "session", msg: "session is required"}
	}
	if tc.closing {
		return &rtError{code: "session_closing", msg: "the session is closing"}
	}
	sf, err := decodeFields(raw)
	if err != nil {
		return err
	}
	var typ, model string
	_, e1 := sf.take("type", &typ)
	_, e2 := sf.take("model", &model)
	if err := firstErr(e1, e2); err != nil {
		return asParam(err, "session")
	}
	if typ != "" && typ != "translation" {
		return unsupportedParam("session.type", "session type %q is not supported here; translation sessions are always \"translation\"", typ)
	}
	if model != "" && model != tc.model {
		return unsupportedParam("session.model", "the model is fixed by the connection URL (%q)", tc.model)
	}
	lang, transcribe, transModel := tc.language, tc.transcribe, tc.transModel
	if raw, ok := sf.takeRaw("audio"); ok && string(raw) != "null" {
		a, err := decodeFields(raw)
		if err != nil {
			return asParam(err, "session.audio")
		}
		if raw, ok := a.takeRaw("input"); ok && string(raw) != "null" {
			in, err := decodeFields(raw)
			if err != nil {
				return asParam(err, "session.audio.input")
			}
			if raw, ok := in.takeRaw("transcription"); ok {
				if string(raw) == "null" {
					transcribe, transModel = false, ""
				} else {
					t, err := decodeFields(raw)
					if err != nil {
						return asParam(err, "session.audio.input.transcription")
					}
					var m string
					_, e := t.take("model", &m)
					if err := firstErr(e, t.rest()); err != nil {
						return asParam(err, "session.audio.input.transcription")
					}
					// model 只是开关：用哪个识别模型由 Vox profile 决定，这里原样回显。
					transcribe, transModel = true, m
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
				return asParam(err, "session.audio.output")
			}
			if _, err := out.take("language", &lang); err != nil {
				return asParam(err, "session.audio.output")
			}
			if err := out.rest(); err != nil {
				return asParam(err, "session.audio.output")
			}
		}
		if err := a.rest(); err != nil {
			return asParam(err, "session.audio")
		}
	}
	if err := sf.rest(); err != nil {
		return asParam(err, "session")
	}
	if tc.sess != nil && lang != tc.language {
		return unsupportedParam("session.audio.output.language", "the target language cannot change after the session has started (it starts with the first audio)")
	}
	tc.language, tc.transcribe, tc.transModel = lang, transcribe, transModel
	tc.send(map[string]any{"type": "session.updated", "session": tc.sessionObject()})
	return nil
}

func (tc *trConn) appendAudio(f fields) error {
	var b64 string
	if _, err := f.take("audio", &b64); err != nil {
		return err
	}
	if err := f.rest(); err != nil {
		return err
	}
	if tc.closing {
		return &rtError{code: "session_closing", msg: "the session is closing; no more audio is accepted"}
	}
	pcm, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(pcm)%2 != 0 {
		return &rtError{code: "invalid_value", param: "audio", msg: "audio must be base64-encoded 24 kHz 16-bit PCM"}
	}
	if len(pcm) == 0 {
		return nil
	}
	if err := tc.start(); err != nil {
		return err
	}
	conv := tc.inRS.Process(nil, samples(pcm))
	tc.inSeq++
	ts := tc.inTS * 1_000_000 / rtRate
	tc.inTS += uint64(len(pcm) / 2)
	return tc.sess.Send(tc.sess.Context(), contract.Frame{
		Kind: contract.KindAudio, Seq: tc.inSeq, TS: int64(ts), Codec: contract.CodecPCM16, Data: pcmBytes(conv),
	})
}

// close 处理 session.close：关闭输入，等模型把剩下的说完（ended 里回 session.closed）。
func (tc *trConn) close(f fields) (bool, error) {
	if err := f.rest(); err != nil {
		return false, err
	}
	if tc.closing {
		return false, nil // 重复的 close 无害
	}
	tc.closing = true
	if tc.sess == nil {
		tc.send(map[string]any{"type": "session.closed"})
		tc.c.Close(websocket.StatusNormalClosure, "session closed")
		return true, nil
	}
	tc.sess.CloseInput()
	return false, nil
}

func (tc *trConn) start() error {
	if tc.sess != nil {
		return nil
	}
	params := make(map[string]any, len(tc.params)+1)
	for k, v := range tc.params {
		params[k] = v
	}
	if tc.language != "" {
		params["target_language"] = tc.language
	}
	var raw json.RawMessage
	if len(params) > 0 {
		raw, _ = json.Marshal(params) // 值都来自 JSON 解码
	}
	sess, err := tc.tenant.Open(tc.ctx, engine.OpenOptions{Profile: tc.model, Mode: contract.Duplex, Params: raw})
	if err != nil {
		return err
	}
	tc.sess = sess
	tc.audio = sess.Subscribe(queue.Realtime, rtAudioBuf, contract.KindAudio)
	tc.other = sess.Subscribe(queue.Reliable, rtOtherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	sess.Start()
	return nil
}

// ---------- 模型输出 ----------

func (tc *trConn) output(f contract.Frame) {
	switch {
	case f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16:
		if tc.outRS == nil {
			return
		}
		pcm := pcmBytes(tc.outRS.Process(nil, samples(f.Data)))
		if len(pcm) == 0 {
			return
		}
		tc.send(map[string]any{
			"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(pcm),
			"sample_rate": rtRate, "channels": 1, "format": "pcm16",
		})
	case isTextDelta(f):
		if len(f.Data) > 0 {
			tc.send(map[string]any{"type": "session.output_transcript.delta", "delta": string(f.Data)})
		}
	case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
		var c contract.Caption
		if json.Unmarshal(f.Data, &c) != nil {
			return
		}
		typ := "session.output_transcript.delta"
		if c.Role == contract.CaptionSource {
			if !tc.transcribe {
				return
			}
			typ = "session.input_transcript.delta"
		}
		key := c.Role + "\x00" + c.ID // 原文和译文的 ID 可能撞
		if !tc.stalled[key] {
			if d, ok := strings.CutPrefix(c.Text, tc.sent[key]); ok {
				if d != "" {
					tc.send(map[string]any{"type": typ, "delta": d})
					tc.sent[key] = c.Text
				}
			} else {
				tc.stalled[key] = true // 改写了已出的字：只追加的增量没法表达，这一句不再发
			}
		}
		if c.Final {
			delete(tc.sent, key)
			delete(tc.stalled, key)
		}
	case f.IsControl(contract.CtlTurnEnd):
		// 没有 response 概念，只把「这一段翻译失败、会话还在」告诉客户端。
		te, _ := contract.ParseTurnEnd(f)
		if te.Reason == contract.TurnError {
			err := turnErr(te)
			status, code := classify(err)
			tc.sendError("", openAIErrorType(status), nilOr(code, "translation_failed"), "", err.Error())
		}
	}
}

func (tc *trConn) drainAudio() {
	for tc.audio != nil {
		select {
		case f, ok := <-tc.audio.C():
			if !ok {
				tc.audio = nil
				return
			}
			tc.output(f)
		default:
			return
		}
	}
}

func (tc *trConn) sessionObject() map[string]any {
	var trans any
	if tc.transcribe {
		trans = map[string]any{"model": tc.transModel}
	}
	output := map[string]any{}
	if tc.language != "" {
		output["language"] = tc.language // openai-node 校验 language 必须是字符串，没有就不写这个键
	}
	return map[string]any{
		"type": "translation", "id": tc.id, "model": tc.model, "expires_at": 0,
		"audio": map[string]any{
			"input":  map[string]any{"transcription": trans, "noise_reduction": nil},
			"output": output,
		},
	}
}
