package dashscope

// 实时音视频翻译（Qwen-LiveTranslate-Realtime），WebSocket Realtime API。
//
// 协议对照：阿里云官方 Python SDK dashscope-sdk-python v2.1.5，
// commit 6ecd574b90d3e02a2de3710032616d956fe14733（2026-12-04），
// 文件 dashscope/resources/audio/realtime.py（_incremental_session / _nested_audio_session 决定 session.update 形状）
// 与 examples/01_atomic_capabilities/audio/realtime_translation.py（事件收发顺序）。
// 事件字段另参照百炼文档「Qwen-LiveTranslate-Realtime 客户端事件 / 服务端事件」（2026-11 版）。
// 协议变化时先对比这两处。
//
// 3.8 与 3.5 是两套字段（SDK 里分别叫 livetranslate_v38 / livetranslate）：
//
//	                  qwen3.8-livetranslate-*                       qwen3.5- / qwen3-livetranslate-*
//	输出模态          session.output_modalities                       session.modalities
//	                  （两代都收 ["text","audio"]（默认）或 ["text"]（只出文本）；只出文本时译文走 response.text.*）
//	音频格式/音色     session.audio.{input.format, output.voice}      session.{input_audio_format, sample_rate, voice}
//	指定源语种        不支持（总是自动识别）                          session.input_audio_transcription.language
//	原文增量          …input_audio_transcription.delta（追加）        …input_audio_transcription.text（text+stash 快照）
//	译文增量          response.audio_transcript.delta（追加）         response.audio_transcript.text（text+stash 快照）
//
// 生命周期：连上 → session.created → 发 session.update → session.updated（发 CtlReady）
// → 持续 input_audio_buffer.append；服务端自己断句并推送结果，不需要 commit / response.create。
// 输入结束发 session.finish，读到 session.finished 才算正常结束（之前的译文都会送达）。
// 每个断句片段的译文以 response.done 收尾，driver 据此发 contract.CtlTurnEnd（原因见 errors.go 的 responseTurnEnd）。
// 上游错误（握手失败、error 事件、网关层错误）按 errors.go 归类成 contract.UpstreamError。

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
)

const (
	liveInRate  = 16000 // 两代模型默认输入 16 kHz 单声道 PCM
	liveOutRate = 24000 // 译音固定 24 kHz 单声道 PCM
	// 单条事件的读上限。默认 32 KiB 对 base64 音频增量太小，读到大包会直接断连。
	liveReadLimit = 8 << 20
)

type liveModel struct {
	cfg config
	key string
	v38 bool
}

func newLiveModel(c config, key string) (contract.Model, error) {
	return &liveModel{cfg: c, key: key, v38: strings.HasPrefix(c.Model, "qwen3.8-livetranslate-")}, nil
}

// wsURL：https://host → wss://host/api-ws/v1/realtime?model=…（SDK: WS_REALTIME_PATH）
func (m *liveModel) wsURL(endpoint string) string {
	return "ws" + strings.TrimPrefix(endpoint, "http") + "/api-ws/v1/realtime?model=" + m.cfg.Model
}

func (m *liveModel) Spec() contract.Spec {
	// 两代都能只出文本（文档「配置语种、模态与音色」），只出文本时目标语种多 31 种（同一张语种表）。
	lt := &contract.LiveTranslate{Targets: liveTargets, AutoSource: true, TextOnly: true, TextTargets: liveTextTargets}
	if !m.v38 {
		lt.Sources = liveSources // 3.8 不能指定源语种，3.5 可以
	}
	return contract.Spec{
		Modes:         []contract.Mode{contract.Duplex},
		Description:   contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:         []contract.Kind{contract.KindAudio},
		Output:        []contract.Kind{contract.KindAudio, contract.KindText},
		LiveTranslate: lt,
		AudioIn:       &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: liveInRate, Channels: 1},
		AudioOut:      &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: liveOutRate, Channels: 1},
		Upstream:      m.cfg.upstream(),
	}
}

// liveParams 是每次会话的调用参数（contract.Call.Params）。
type liveParams struct {
	Target string `json:"target_language"` // 目标语种代码，如 zh、en；空 = 服务端默认（en）
	Source string `json:"source_language"` // 源语种代码；空或 "auto" = 自动识别（3.8 只能自动）
	Voice  string `json:"voice"`           // 译音音色；空 = 服务端默认
	// Modality：空或 audio = 文本 + 译音；text = 只出文本（contract.LiveTranslate 的统一参数）。
	Modality string `json:"modality"`
}

// textOnly 校验 modality 并报告是否只出文本。
func (p liveParams) textOnly() (bool, error) {
	switch p.Modality {
	case "", "audio":
		return false, nil
	case "text":
		if p.Voice != "" {
			return false, fmt.Errorf("%w: dashscope: 只出文本（modality=text）时没有译音，不能指定 voice", contract.ErrBadInput)
		}
		return true, nil
	}
	return false, fmt.Errorf("%w: dashscope: modality 只能是 audio 或 text，收到 %q", contract.ErrBadInput, p.Modality)
}

func (m *liveModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	var p liveParams
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("dashscope: bad params: %w", err)
		}
	}
	if p.Source == "auto" {
		p.Source = ""
	}
	if m.v38 && p.Source != "" {
		return fmt.Errorf("dashscope: %s 不支持指定源语种（总是自动识别），请改用 qwen3.5-livetranslate-flash-realtime", m.cfg.Model)
	}
	if _, err := p.textOnly(); err != nil {
		return err
	}

	// 发送与接收各占一个 goroutine。发送方出错时用 cancel(cause) 叫停接收方的 Read，
	// 接收方最后用 context.Cause 拿到真正的原因。
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// 建连 + 握手都不读调用方的输入，地域没确定时可以换个地域重来（见 region.go）。
	var conn *websocket.Conn
	var r *liveReceiver
	err := m.cfg.reg.try(func(endpoint string) error {
		cn, resp, err := websocket.Dial(ctx, m.wsURL(endpoint), &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + m.key}},
		})
		if err != nil {
			return dialError(err, resp)
		}
		cn.SetReadLimit(liveReadLimit)
		rc := &liveReceiver{m: m, conn: cn, call: c, refs: map[string]string{}, text: map[string]string{}}
		if err := rc.handshake(ctx, m.sessionUpdate(p)); err != nil {
			cn.CloseNow()
			return err
		}
		conn, r = cn, rc
		return nil
	})
	if err != nil {
		return err
	}
	// CloseNow 只关 TCP 不做关闭握手：走到这里要么已收到 session.finished，要么出错/被取消，
	// 都没有必要再等对端回 close 帧。
	defer conn.CloseNow()
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	go func() {
		if err := m.send(ctx, conn, c.In); err != nil {
			cancel(err)
		}
	}()
	err = r.loop(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return cause // ctx 被取消导致的读错误，报真正的原因（发送失败或调用方取消）
	}
	return err
}

// sessionUpdate 按模型代际构造 session.update 的 session 对象。
// 字段形状与 SDK 的 _incremental_session（3.5）和 _nested_audio_session（3.8）产出一致。
// 只出文本时模态写 ["text"]（文档同页的 3.5 示例 configure_session 与 3.8 的 update_session(output_modalities=["text"])），
// 其余字段不变（文档示例只出文本时也照样带 output_audio_format）。调用前 Run 已用 textOnly 校验过参数。
func (m *liveModel) sessionUpdate(p liveParams) map[string]any {
	s := map[string]any{}
	if p.Target != "" {
		s["translation"] = map[string]any{"language": p.Target}
	}
	modalities := []string{"text", "audio"}
	if text, _ := p.textOnly(); text {
		modalities = []string{"text"}
	}
	if m.v38 {
		s["output_modalities"] = modalities
		output := map[string]any{}
		if p.Voice != "" {
			output["voice"] = p.Voice
		}
		s["audio"] = map[string]any{
			"input":  map[string]any{"format": map[string]any{"type": "pcm", "sample_rate": liveInRate}},
			"output": output,
		}
		return s
	}
	s["modalities"] = modalities
	s["input_audio_format"] = "pcm"
	s["output_audio_format"] = "pcm"
	s["sample_rate"] = liveInRate
	if p.Voice != "" {
		s["voice"] = p.Voice
	}
	asr := map[string]any{"model": "qwen3-asr-flash-realtime"} // SDK 开启识别时填的就是这个
	if p.Source != "" {
		asr["language"] = p.Source
	}
	s["input_audio_transcription"] = asr
	return s
}

// send 把输入音频逐帧转成 input_audio_buffer.append；输入关闭时发 session.finish。
func (m *liveModel) send(ctx context.Context, conn *websocket.Conn, in <-chan contract.Frame) error {
	for {
		select {
		case <-ctx.Done():
			return nil // 接收方已结束或调用方取消，原因由 Run 统一报告
		case f, ok := <-in:
			if !ok {
				return writeEvent(ctx, conn, map[string]any{"type": "session.finish"})
			}
			if f.Kind != contract.KindAudio {
				continue // 翻译模型没有打断的概念，文本/控制帧直接忽略
			}
			if f.Codec != contract.CodecPCM16 {
				return fmt.Errorf("dashscope: livetranslate wants %s audio, got %q", contract.CodecPCM16, f.Codec)
			}
			ev := map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(f.Data)}
			if err := writeEvent(ctx, conn, ev); err != nil {
				return err
			}
		}
	}
}

func writeEvent(ctx context.Context, conn *websocket.Conn, ev map[string]any) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	// coder/websocket 的 Write 可以和 Read 并发调用，所以发送 goroutine 不用和接收方加锁。
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("dashscope: send: %w", err)
	}
	return nil
}

// liveEvent 是服务端事件里我们用到的字段并集。
type liveEvent struct {
	Type           string `json:"type"`
	ItemID         string `json:"item_id"`
	PreviousItemID string `json:"previous_item_id"`
	Delta          string `json:"delta"`
	Text           string `json:"text"`
	Stash          string `json:"stash"`
	Transcript     string `json:"transcript"`
	Item           struct {
		ID string `json:"id"`
	} `json:"item"`
	Response struct {
		Status        string             `json:"status"`
		StatusDetails *liveStatusDetails `json:"status_details"`
		Usage         *liveUsage         `json:"usage"`
	} `json:"response"`
	Error *struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	// 网关层的错误（如额度用尽 AllocationQuota.FreeTierOnly）不是标准 error 事件：
	// 没有 type，code/message 在顶层，发完就断开。
	Code    string `json:"code"`
	Message string `json:"message"`
}

// liveUsage 是 response.done 里的 response.usage。
//
// 字段以百炼文档「Qwen-LiveTranslate-Realtime 服务端事件」（2026-11 版）为准：
// 会话截至当前响应的累计值（每次 response.done 都是累计，不是本次增量）；
//
//	input_tokens_details   text_tokens（固定系统提示，不计费）、audio_tokens、video_tokens（图片输入）
//	output_tokens_details  text_tokens、audio_tokens
//
// 官方 SDK 只把 usage 原样透传（examples/…/realtime_translation.py 直接打印），不解析字段；
// 它的测试样例 tests/test_audio_ws_integration.py 写成单数的 input_token_details / output_token_details
// （OpenAI Realtime 的拼法），两种拼法都认。
type liveUsage struct {
	InputTokens  int64             `json:"input_tokens"`
	OutputTokens int64             `json:"output_tokens"`
	InDetails    *liveUsageDetails `json:"input_tokens_details"`
	InDetailsS   *liveUsageDetails `json:"input_token_details"`
	OutDetails   *liveUsageDetails `json:"output_tokens_details"`
	OutDetailsS  *liveUsageDetails `json:"output_token_details"`
}

type liveUsageDetails struct {
	TextTokens  int64 `json:"text_tokens"`
	AudioTokens int64 `json:"audio_tokens"`
	VideoTokens int64 `json:"video_tokens"`
}

func (u *liveUsage) toContract() contract.Usage {
	cu := contract.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if d := cmp.Or(u.InDetails, u.InDetailsS); d != nil {
		cu.InputAudioTokens, cu.InputImageTokens = d.AudioTokens, d.VideoTokens
	}
	if d := cmp.Or(u.OutDetails, u.OutDetailsS); d != nil {
		cu.OutputAudioTokens = d.AudioTokens
	}
	return cu
}

// usageDelta 是两次累计值之差。只涉及 liveUsage 能填的几个字段。
func usageDelta(cur, prev contract.Usage) contract.Usage {
	return contract.Usage{
		InputTokens:       cur.InputTokens - prev.InputTokens,
		OutputTokens:      cur.OutputTokens - prev.OutputTokens,
		InputAudioTokens:  cur.InputAudioTokens - prev.InputAudioTokens,
		InputImageTokens:  cur.InputImageTokens - prev.InputImageTokens,
		OutputAudioTokens: cur.OutputAudioTokens - prev.OutputAudioTokens,
	}
}

// liveReceiver 持有接收侧的状态。只在接收 goroutine 里用，不需要锁。
type liveReceiver struct {
	m    *liveModel
	conn *websocket.Conn
	call contract.Call

	refs map[string]string // 译文消息项 ID → 对应原文（识别）消息项 ID
	text map[string]string // 3.8 增量累加中的文本，按消息项 ID

	used contract.Usage // response.done 给的是累计用量，这里记上次值以便上报增量
}

func (r *liveReceiver) next(ctx context.Context) (liveEvent, error) {
	var ev liveEvent
	_, data, err := r.conn.Read(ctx)
	if err != nil {
		var ce websocket.CloseError
		if errors.As(err, &ce) {
			// 比如 1007 "Requests rate limit exceeded"、或 60 秒无语义结果后服务端主动断开。
			return ev, fmt.Errorf("dashscope: connection closed by server: %d %s", ce.Code, ce.Reason)
		}
		return ev, fmt.Errorf("dashscope: receive: %w", err)
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return ev, fmt.Errorf("dashscope: bad event: %w", err)
	}
	return ev, ev.err()
}

// err 返回事件里报的上游错误（标准 error 事件或网关层的顶层 code），没有则为 nil。
func (ev liveEvent) err() error {
	if ev.Type == "error" && ev.Error != nil {
		return fmt.Errorf("dashscope: %w", classify(0, cmp.Or(ev.Error.Code, ev.Error.Type), ev.Error.Message))
	}
	if ev.Type == "" && ev.Code != "" {
		return fmt.Errorf("dashscope: %w", classify(0, ev.Code, ev.Message))
	}
	return nil
}

// handshake 等 session.created，发配置，再等 session.updated。
func (r *liveReceiver) handshake(ctx context.Context, session map[string]any) error {
	sentUpdate := false
	for {
		ev, err := r.next(ctx)
		if err != nil {
			return err
		}
		switch ev.Type {
		case "session.created":
			if !sentUpdate {
				if err := writeEvent(ctx, r.conn, map[string]any{"type": "session.update", "session": session}); err != nil {
					return err
				}
				sentUpdate = true
			}
		case "session.updated":
			return nil
		}
	}
}

func (r *liveReceiver) loop(ctx context.Context) error {
	for {
		ev, err := r.next(ctx)
		if err != nil {
			return err
		}
		if err := r.handle(ctx, ev); err != nil {
			if errors.Is(err, errFinished) {
				return nil
			}
			return err
		}
	}
}

var errFinished = errors.New("session finished")

func (r *liveReceiver) handle(ctx context.Context, ev liveEvent) error {
	out := r.call.Out
	switch ev.Type {
	case "response.audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(ev.Delta)
		if err != nil {
			return fmt.Errorf("dashscope: bad audio delta: %w", err)
		}
		return out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})

	case "conversation.item.created":
		// 同一个断句片段，服务端先建识别结果消息项，再建翻译消息项，后者的 previous_item_id 指向前者。
		if ev.PreviousItemID != "" && ev.Item.ID != "" {
			r.refs[ev.Item.ID] = ev.PreviousItemID
		}

	// —— 原文 ——
	case "conversation.item.input_audio_transcription.delta": // 3.8：追加
		r.text[ev.ItemID] += ev.Delta
		return r.caption(ctx, contract.CaptionSource, ev.ItemID, r.text[ev.ItemID], false)
	case "conversation.item.input_audio_transcription.text": // 3.5：已确认 + 待确认
		return r.caption(ctx, contract.CaptionSource, ev.ItemID, ev.Text+ev.Stash, false)
	case "conversation.item.input_audio_transcription.completed":
		delete(r.text, ev.ItemID)
		return r.caption(ctx, contract.CaptionSource, ev.ItemID, ev.Transcript, true)

	// —— 译文 ——
	case "response.audio_transcript.delta", "response.text.delta": // 3.8
		r.text[ev.ItemID] += ev.Delta
		return r.caption(ctx, contract.CaptionTarget, ev.ItemID, r.text[ev.ItemID], false)
	case "response.audio_transcript.text", "response.text.text": // 3.5
		return r.caption(ctx, contract.CaptionTarget, ev.ItemID, ev.Text+ev.Stash, false)
	case "response.audio_transcript.done", "response.text.done":
		final := ev.Transcript
		if ev.Type == "response.text.done" {
			final = ev.Text
		}
		err := r.caption(ctx, contract.CaptionTarget, ev.ItemID, final, true)
		delete(r.text, ev.ItemID)
		delete(r.refs, ev.ItemID)
		return err

	case "response.done":
		// 一个断句片段的译文说完了：先报用量，再发 turn_end（原因按 response.status，见 responseTurnEnd）。
		if u := ev.Response.Usage; u != nil {
			cur := u.toContract()
			r.call.Report(usageDelta(cur, r.used))
			r.used = cur
		}
		return out.Put(ctx, responseTurnEnd(ev.Response.Status, ev.Response.StatusDetails).Frame())

	case "session.finished":
		return errFinished
	}
	return nil
}

func (r *liveReceiver) caption(ctx context.Context, role, id, text string, final bool) error {
	c := contract.Caption{Role: role, ID: id, Text: text, Final: final}
	if role == contract.CaptionTarget {
		c.Ref = r.refs[id]
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return r.call.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
}

// dialError 把握手失败整理成可读错误。resp 的 body 最多可读 1 KiB（coder/websocket 的约定），
// 百炼会在里面放 JSON 错误说明。请求头里的密钥不会出现在这里。
func dialError(err error, resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("dashscope: connect: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("dashscope: connect: %w", httpError(resp.StatusCode, body))
}
