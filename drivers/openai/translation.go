package openai

// 实时翻译（gpt-realtime-translate），WebSocket /v1/realtime/translations。**仅对照文档 / SDK，未真测。**
//
// 协议出处：
//   - 握手：openai-python 3.65.0 resources/realtime/translations/translations.py 的 _connect_ws / _prepare_url，
//     实际发出的握手录在 testdata/sdk_translation.json；
//   - 事件：https://developers.openai.com/api/docs/guides/realtime-translation.md（流程）和
//     https://developers.openai.com/api/reference/resources/realtime/translation-client-events.md /
//     translation-server-events.md（字段与样例），2026-12-06 取。
//
// 生命周期（和阿里云 livetranslate 几乎一一对应，没有 response 概念）：
// 连上 → session.created → 发 session.update（目标语种、原文转写）→ session.updated（发 CtlReady）
// → 持续 session.input_audio_buffer.append（24 kHz PCM16，按 200 ms 一块，文档建议）
// → 输入结束发 session.close，读到 session.closed 才算正常结束（之前的译文都会送达）。
//
// 输出：session.output_audio.delta → 音频帧；session.input_transcript.delta / session.output_transcript.delta
// 是只追加的文本片段，没有句子 ID、没有「这句说完」的事件，所以用 drivers/internal/caption 按句末标点
// 和静默分句。原文和译文之间也没有对应关系，译文字幕的 Ref 留空。
//
// 结束信号：不发 contract.CtlTurnEnd 的 stop / length 等。这个协议没有 response / 轮次：译文是一条连续的流，
// 没有「这一段说完了」的事件（只有整个会话的 session.closed），硬切轮次只能靠 driver 猜，契约要求发了就要如实，
// 所以不发；网关（/v1/realtime 兼容接口）照旧按安静兜底。唯一的例外是可恢复的 error 事件：按契约发
// TurnEnd{Reason: error}（「出错了、会话还在」），/v1/realtime/translations 网关会把它转成 error 事件。
// 错误规则同 errors.go：握手阶段的 error 致命；之后 error 不结束会话，服务端随后关连接才算致命。
//
// 用量：协议里没有任何用量事件（目录按输入音频秒数计价，但上游不报），按契约规矩不估算，不调 Report。
// 计费钩子因此会得到 engine.ErrNoUsage。
//
// 没把握的地方：
//   - session.update 里只能改 audio.output.language、audio.input.transcription、audio.input.noise_reduction；
//     没有源语种和音色参数（文档说自动识别、音色不可选），所以 source_language / voice 直接报错。
//   - 也没有输出模态字段（翻译会话总是出译音 + 文字），不能只出文字：contract.LiveTranslate 的
//     modality=text 直接报错，TextOnly 不声明。
//   - 输出音频的 sample_rate 文档写「默认 24000」，我们按 24 kHz 声明；收到别的采样率时报错而不是瞎播。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/caption"
	"github.com/w23x0/Vox/drivers/internal/wsx"
)

const (
	rtRate = 24000 // 两种实时协议的 WebSocket 音频都只收 / 出 24 kHz 单声道 PCM16
	// trChunk 是 200 ms 的字节数：文档说翻译引擎按 200 ms 一帧消费，短了服务端也是攒着。
	trChunk = rtRate * 2 / 5
	// readLimit：单条事件的读上限。默认 32 KiB 对 base64 音频增量太小。
	readLimit = 8 << 20
	// captionIdle：译文 / 原文多久没有新增量就把当前句子定稿。
	captionIdle = 1500 * time.Millisecond
)

type translationModel struct {
	cfg config
	key string
}

func (m *translationModel) Spec() contract.Spec {
	return contract.Spec{
		Modes:       []contract.Mode{contract.Duplex},
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindAudio},
		Output:      []contract.Kind{contract.KindAudio, contract.KindText},
		// 文档没给目标语种表（Targets 留空 = 没有官方语种表），源语种总是自动识别。
		LiveTranslate: &contract.LiveTranslate{AutoSource: true},
		AudioIn:       &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtRate, Channels: 1},
		AudioOut:      &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtRate, Channels: 1},
		Upstream:      m.cfg.upstream(),
	}
}

// translationParams 是每次会话的调用参数（contract.Call.Params），参数名和 dashscope livetranslate 一致。
type translationParams struct {
	Target             string `json:"target_language"`     // 目标语种代码；空 = 服务端默认
	Source             string `json:"source_language"`     // 只接受空或 auto：上游总是自动识别
	Voice              string `json:"voice"`               // 不支持：上游不能选音色
	TranscriptionModel string `json:"transcription_model"` // 覆盖配置；"none" = 不要原文字幕
	Modality           string `json:"modality"`            // 只接受空或 audio：上游不能只出文字
}

func (m *translationModel) wsURL() string {
	return wsx.HTTPToWS(m.cfg.Endpoint) + "/realtime/translations?" + url.Values{"model": {m.cfg.Model}}.Encode()
}

// sessionUpdate 构造 session.update 事件，形状同参考文档的 session.update Example。
func (m *translationModel) sessionUpdate(p translationParams) map[string]any {
	audio := map[string]any{}
	if p.Target != "" {
		audio["output"] = map[string]any{"language": p.Target}
	}
	if tm := transcription(m.cfg.TranscriptionModel, p.TranscriptionModel); tm != "" {
		audio["input"] = map[string]any{"transcription": map[string]any{"model": tm}}
	}
	return map[string]any{"type": "session.update", "session": map[string]any{"audio": audio}}
}

func (m *translationModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	var p translationParams
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("%w: openai: bad params: %v", contract.ErrBadInput, err)
		}
	}
	if p.Source != "" && p.Source != "auto" {
		return fmt.Errorf("%w: openai: %s 总是自动识别源语种，不能指定 source_language", contract.ErrBadInput, m.cfg.Model)
	}
	if p.Voice != "" {
		return fmt.Errorf("%w: openai: %s 不能选择音色", contract.ErrBadInput, m.cfg.Model)
	}
	if p.Modality != "" && p.Modality != "audio" {
		return fmt.Errorf("%w: openai: %s 总是输出译音，不能只出文字（modality=%q）", contract.ErrBadInput, m.cfg.Model, p.Modality)
	}

	conn, resp, err := websocket.Dial(ctx, m.wsURL(), &websocket.DialOptions{HTTPHeader: authHeader(m.key)})
	if err != nil {
		return dialError(err, resp)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimit)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := &trReceiver{
		call: c,
		msgs: wsx.Pump(ctx, conn),
		src:  caption.New(contract.CaptionSource, "src", true),
		tgt:  caption.New(contract.CaptionTarget, "tgt", true),
	}
	if err := r.handshake(ctx, conn, m.sessionUpdate(p)); err != nil {
		return err
	}
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	go func() {
		if err := sendTranslation(ctx, conn, c.In); err != nil {
			cancel(err)
		}
	}()
	err = r.loop(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return cause // 读错误是 ctx 取消引起的：报真正的原因（发送失败或调用方取消）
	}
	return err
}

// sendTranslation 把输入音频攒成 200 ms 一块发出去；输入关闭时发掉零头再发 session.close。
func sendTranslation(ctx context.Context, conn *websocket.Conn, in <-chan contract.Frame) error {
	buf := make([]byte, 0, trChunk*2)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		err := writeJSON(ctx, conn, map[string]any{"type": "session.input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(buf)})
		buf = buf[:0]
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case f, ok := <-in:
			if !ok {
				if err := flush(); err != nil {
					return err
				}
				return writeJSON(ctx, conn, map[string]any{"type": "session.close"})
			}
			if f.Kind != contract.KindAudio {
				continue // 翻译没有打断的概念，文本 / 控制帧忽略（和 dashscope livetranslate 一致）
			}
			if f.Codec != contract.CodecPCM16 {
				return fmt.Errorf("%w: openai: translation wants %s audio, got %q", contract.ErrBadInput, contract.CodecPCM16, f.Codec)
			}
			buf = append(buf, f.Data...)
			if len(buf) >= trChunk {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, ev any) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	// coder/websocket 的 Write 可以和 Read 并发，发送 goroutine 不用和接收方加锁。
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("openai: send: %w", err)
	}
	return nil
}

// trEvent 是翻译服务端事件里用到的字段并集。
type trEvent struct {
	Type       string      `json:"type"`
	Delta      string      `json:"delta"`
	SampleRate int         `json:"sample_rate"`
	Channels   int         `json:"channels"`
	Format     string      `json:"format"`
	Error      *errorEvent `json:"error"`
}

type trReceiver struct {
	call     contract.Call
	msgs     <-chan wsx.Msg
	src, tgt *caption.Segmenter
	ready    bool        // 握手完成（session.updated 之后）
	lastErr  *errorEvent // 最近一条 error 事件；之后服务端关连接时作为结束原因
}

func (r *trReceiver) next(ctx context.Context) (trEvent, error) {
	var ev trEvent
	select {
	case <-ctx.Done():
		return ev, ctx.Err()
	case m, ok := <-r.msgs:
		if !ok {
			return ev, errors.New("openai: connection closed")
		}
		return r.decode(m)
	}
}

func (r *trReceiver) decode(m wsx.Msg) (trEvent, error) {
	var ev trEvent
	if m.Err != nil {
		return ev, closedError(m.Err, r.lastErr)
	}
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return ev, fmt.Errorf("openai: bad event: %w", err)
	}
	if ev.Type == "error" && ev.Error != nil && !ignorable(ev.Error) {
		r.lastErr = ev.Error
		if !r.ready { // 握手阶段的 error：会话配置被拒，致命
			return ev, fmt.Errorf("openai: %w", ev.Error.classify(0))
		}
	}
	return ev, nil
}

// handshake 等 session.created，发配置，再等 session.updated。
func (r *trReceiver) handshake(ctx context.Context, conn *websocket.Conn, update map[string]any) error {
	for {
		ev, err := r.next(ctx)
		if err != nil {
			return err
		}
		switch ev.Type {
		case "session.created":
			if err := writeJSON(ctx, conn, update); err != nil {
				return err
			}
		case "session.updated":
			r.ready = true
			return nil
		}
	}
}

func (r *trReceiver) loop(ctx context.Context) error {
	idle := time.NewTimer(captionIdle)
	idle.Stop()
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-idle.C:
			if err := r.emit(ctx, append(r.src.Break(), r.tgt.Break()...)); err != nil {
				return err
			}
		case m, ok := <-r.msgs:
			if !ok {
				return errors.New("openai: connection closed")
			}
			ev, err := r.decode(m)
			if err != nil {
				return err
			}
			done, err := r.handle(ctx, ev)
			if err != nil || done {
				return err
			}
			if ev.Type == "session.input_transcript.delta" || ev.Type == "session.output_transcript.delta" {
				idle.Reset(captionIdle)
			}
		}
	}
}

// handle 处理一个服务端事件；done = 会话正常结束。
func (r *trReceiver) handle(ctx context.Context, ev trEvent) (done bool, err error) {
	switch ev.Type {
	case "session.output_audio.delta":
		if (ev.SampleRate != 0 && ev.SampleRate != rtRate) || ev.Channels > 1 || (ev.Format != "" && ev.Format != "pcm16") {
			return false, fmt.Errorf("openai: unexpected output audio %s %d Hz × %d", ev.Format, ev.SampleRate, ev.Channels)
		}
		pcm, err := base64.StdEncoding.DecodeString(ev.Delta)
		if err != nil {
			return false, fmt.Errorf("openai: bad audio delta: %w", err)
		}
		return false, r.call.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})
	case "session.input_transcript.delta":
		return false, r.emit(ctx, r.src.Append(ev.Delta))
	case "session.output_transcript.delta":
		return false, r.emit(ctx, r.tgt.Append(ev.Delta))
	case "session.closed":
		return true, r.emit(ctx, append(r.src.Break(), r.tgt.Break()...))
	case "error": // 握手之后的 error：可恢复（见 errors.go）
		if ev.Error != nil && !ignorable(ev.Error) {
			return false, r.call.Out.Put(ctx, eventTurnEnd(ev.Error).Frame())
		}
	}
	return false, nil
}

func (r *trReceiver) emit(ctx context.Context, cs []contract.Caption) error {
	return putCaptions(ctx, r.call.Out, cs)
}

func putCaptions(ctx context.Context, out contract.Sink, cs []contract.Caption) error {
	for _, c := range cs {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err := out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
			return err
		}
	}
	return nil
}
