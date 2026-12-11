package openai

// 实时对话（GA 版 Realtime，gpt-realtime-*），WebSocket /v1/realtime。**仅对照文档 / SDK，未真测。**
//
// 协议出处：
//   - 握手和客户端消息：openai-python 3.65.0 client.realtime.connect 与它的类型化方法（session.update、
//     input_audio_buffer.append、conversation.item.create、response.create / cancel），录在 testdata/sdk_realtime.json；
//   - 服务端事件：https://developers.openai.com/api/reference/resources/realtime/server-events.md 的样例（2026-12-06 取），
//     类型对照 openai-python 3.65.0 types/realtime。
//
// 会话：连上 → session.created → 发 session.update（type=realtime、输出模态、24 kHz PCM、server_vad、音色、可选转写）
// → session.updated（发 CtlReady）。之后：
//
//	音频帧                  input_audio_buffer.append（server_vad 自己断句、自己开 response）
//	纯文本帧 / user 消息     conversation.item.create（input_text）+ response.create
//	system / assistant 消息  conversation.item.create（不触发回答）
//	CtlInterrupt            有 response 在进行时发 response.cancel
//	输入关闭                 等进行中的 response 结束（最多 rtDrain）再返回；上游没有「结束会话」事件
//
// 输出：
//
//	response.output_audio.delta                      音频帧（24 kHz）
//	response.output_audio_transcript.delta / .done   译文 / 回答字幕（Caption target，ID = item_id）
//	response.output_text.delta                       纯文本增量帧（输出模态为 text 时）
//	conversation.item.input_audio_transcription.*    原文字幕（Caption source，ID = item_id；要开转写才有）
//	response.done                                    用量（每个 response 一份，非累计），然后发 contract.CtlTurnEnd
//	                                                 （原因按 status / status_details，见 errors.go 的 responseTurnEnd）
//
// 错误：握手被拒按 HTTP 状态码和错误体归成 contract.UpstreamError；error 事件按 errors.go 的规则分可恢复和致命
// （握手阶段致命；之后不结束会话，发 TurnEnd{Reason: error}，服务端随后关连接才算致命）。
// response.done 的 status = failed 只是这一轮失败，发 TurnEnd{Reason: error}，会话继续。
//
// 没把握的地方：
//   - usage.input_token_details 里 text/audio/image_tokens 是否含缓存部分：参考文档的 response.done 样例里
//     text 119 + audio 13 = input 132、cached 64 全是 text，说明含；我们据此把缓存部分从音频 / 图片细分里扣掉，
//     免得和 CacheReadTokens 重复（契约要求细分互不重叠）。缓存的音频 token 因此按目录的 cache_read 单价计。
//   - 转写模型的用量（conversation.item.input_audio_transcription.completed 里的 usage）是另一个模型、另一份价目，
//     契约的 Usage 只对应 Spec.Upstream 一个模型，所以不报。开了转写的会话，计费会少算这部分。
//   - 译文字幕的 Ref 取「response 开始时最近一次提交的用户音频条目」，没有上游字段直接给出这个对应关系。
//   - error 事件的可恢复 / 致命只按「服务端随后关不关连接」判断（SDK 和文档都没有按错误码区分的说明）；
//     有 response 进行中时来的 error 不单独发 TurnEnd，假定那个 response 会自己以 response.done 收尾。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsx"
)

// rtDrain：输入关闭后最多等进行中的 response 多久。
const rtDrain = 15 * time.Second

type realtimeModel struct {
	cfg config
	key string
}

func (m *realtimeModel) Spec() contract.Spec {
	return contract.Spec{
		Modes:       []contract.Mode{contract.Duplex},
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindAudio, contract.KindText},
		Output:      []contract.Kind{contract.KindAudio, contract.KindText},
		AudioIn:     &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtRate, Channels: 1},
		AudioOut:    &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtRate, Channels: 1},
		Upstream:    m.cfg.upstream(),
	}
}

// realtimeParams 是每次会话的调用参数。voice / source_language 和兼容网关 /v1/realtime 映射过来的名字一致。
type realtimeParams struct {
	Voice              string `json:"voice"`
	Source             string `json:"source_language"`     // 原文转写的语种提示；auto / 空 = 不提示
	TranscriptionModel string `json:"transcription_model"` // 覆盖配置；给了 source_language 但没配模型时用 gpt-4o-mini-transcribe
	Modality           string `json:"modality"`            // audio（默认）/ text
	Instructions       string `json:"instructions"`
}

func (m *realtimeModel) wsURL() string {
	return wsx.HTTPToWS(m.cfg.Endpoint) + "/realtime?" + url.Values{"model": {m.cfg.Model}}.Encode()
}

// sessionUpdate 构造 session.update，字段形状对照 testdata/sdk_realtime.json 里 SDK 发出的那条。
func (m *realtimeModel) sessionUpdate(p realtimeParams) (map[string]any, error) {
	modality := p.Modality
	switch modality {
	case "":
		modality = "audio"
	case "audio", "text":
	default:
		return nil, fmt.Errorf("%w: openai: modality must be audio or text, got %q", contract.ErrBadInput, p.Modality)
	}
	pcm := map[string]any{"type": "audio/pcm", "rate": rtRate}
	input := map[string]any{"format": pcm, "turn_detection": map[string]any{"type": "server_vad"}}
	src := p.Source
	if src == "auto" {
		src = ""
	}
	tm := transcription(m.cfg.TranscriptionModel, p.TranscriptionModel)
	if tm == "" && src != "" && p.TranscriptionModel != "none" && m.cfg.TranscriptionModel != "none" {
		tm = "gpt-4o-mini-transcribe"
	}
	if tm != "" {
		t := map[string]any{"model": tm}
		if src != "" {
			t["language"] = src
		}
		input["transcription"] = t
	}
	output := map[string]any{"format": pcm}
	if p.Voice != "" {
		output["voice"] = p.Voice
	}
	s := map[string]any{
		"type":              "realtime",
		"output_modalities": []string{modality},
		"audio":             map[string]any{"input": input, "output": output},
	}
	if p.Instructions != "" {
		s["instructions"] = p.Instructions
	}
	return map[string]any{"type": "session.update", "session": s}, nil
}

func (m *realtimeModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	var p realtimeParams
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("%w: openai: bad params: %v", contract.ErrBadInput, err)
		}
	}
	update, err := m.sessionUpdate(p)
	if err != nil {
		return err
	}

	conn, resp, err := websocket.Dial(ctx, m.wsURL(), &websocket.DialOptions{HTTPHeader: authHeader(m.key)})
	if err != nil {
		return dialError(err, resp)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimit)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	st := &rtState{inputDone: make(chan struct{})}
	r := &rtReceiver{call: c, msgs: wsx.Pump(ctx, conn), st: st,
		text: map[string]string{}, refs: map[string]string{}}
	if err := r.handshake(ctx, conn, update); err != nil {
		return err
	}
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	go func() {
		if err := sendRealtime(ctx, conn, c.In, st); err != nil {
			cancel(err)
		}
	}()
	err = r.loop(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return cause
	}
	return err
}

// rtState 是发送和接收两个 goroutine 共享的一点状态。
type rtState struct {
	active    atomic.Bool   // 有 response 在进行（response.created 到 response.done 之间）
	inputDone chan struct{} // 发送方关闭：输入已结束
}

func sendRealtime(ctx context.Context, conn *websocket.Conn, in <-chan contract.Frame, st *rtState) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case f, ok := <-in:
			if !ok {
				close(st.inputDone)
				return nil
			}
			evs, err := realtimeEvents(f, st.active.Load())
			if err != nil {
				return err
			}
			for _, ev := range evs {
				if err := writeJSON(ctx, conn, ev); err != nil {
					return err
				}
			}
		}
	}
}

// realtimeEvents 把一帧输入翻成要发的客户端事件。图片等还不支持的帧忽略（契约里也还没有）；
// message 帧格式不对或用了不支持的角色 / 片段时报 ErrBadInput，不悄悄丢掉。
func realtimeEvents(f contract.Frame, active bool) ([]map[string]any, error) {
	switch {
	case f.Kind == contract.KindAudio:
		if f.Codec != contract.CodecPCM16 {
			return nil, fmt.Errorf("%w: openai: realtime wants %s audio, got %q", contract.ErrBadInput, contract.CodecPCM16, f.Codec)
		}
		return []map[string]any{{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(f.Data)}}, nil
	case f.IsControl(contract.CtlInterrupt):
		if active {
			return []map[string]any{{"type": "response.cancel"}}, nil
		}
	case f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == ""):
		return []map[string]any{itemCreate(contract.RoleUser, string(f.Data)), {"type": "response.create"}}, nil
	case f.Kind == contract.KindText && f.Codec == contract.CodecMessage:
		msg, text, err := decodeMessage(f.Data)
		if err != nil {
			return nil, err
		}
		evs := []map[string]any{itemCreate(msg.Role, text)}
		if msg.Role == contract.RoleUser {
			evs = append(evs, map[string]any{"type": "response.create"})
		}
		return evs, nil
	}
	return nil, nil
}

// decodeMessage 解析 message 帧，取出纯文本。只认 system / user / assistant 和文本片段。
func decodeMessage(data []byte) (contract.Message, string, error) {
	var m contract.Message
	if err := json.Unmarshal(data, &m); err != nil {
		return m, "", fmt.Errorf("%w: openai: bad message frame: %v", contract.ErrBadInput, err)
	}
	switch m.Role {
	case contract.RoleSystem, contract.RoleUser, contract.RoleAssistant:
	default:
		return m, "", fmt.Errorf("%w: openai: role %q not supported", contract.ErrBadInput, m.Role)
	}
	var sb strings.Builder
	for _, p := range m.Content {
		if p.Type != contract.PartText {
			return m, "", fmt.Errorf("%w: openai: content part type %q not supported", contract.ErrBadInput, p.Type)
		}
		sb.WriteString(p.Text)
	}
	return m, sb.String(), nil
}

// itemCreate 构造 conversation.item.create。user / system 的内容片段是 input_text，assistant 的是 output_text
// （openai-python types/realtime/realtime_conversation_item_*_message_param.py）。
func itemCreate(role, text string) map[string]any {
	part := "input_text"
	if role == contract.RoleAssistant {
		part = "output_text"
	}
	return map[string]any{"type": "conversation.item.create", "item": map[string]any{
		"type": "message", "role": role, "content": []map[string]any{{"type": part, "text": text}},
	}}
}

// rtEvent 是对话服务端事件里用到的字段并集。
type rtEvent struct {
	Type       string      `json:"type"`
	ItemID     string      `json:"item_id"`
	Delta      string      `json:"delta"`
	Transcript string      `json:"transcript"`
	Error      *errorEvent `json:"error"`
	Response   struct {
		Status        string         `json:"status"`
		StatusDetails *statusDetails `json:"status_details"`
		Usage         *rtUsage       `json:"usage"`
	} `json:"response"`
}

// rtUsage 是 response.done 的 response.usage（openai-python types/realtime/realtime_response_usage*.py）。
// 文档：「Usage statistics for the Response, this will correspond to billing」，每个 response 一份。
// 缓存 token 是输入 token 的子集。
type rtUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	InputTokenDetails *struct {
		TextTokens          int64        `json:"text_tokens"`
		AudioTokens         int64        `json:"audio_tokens"`
		ImageTokens         int64        `json:"image_tokens"`
		CachedTokens        int64        `json:"cached_tokens"`
		CachedTokensDetails *tokenDetail `json:"cached_tokens_details"`
	} `json:"input_token_details"`
	OutputTokenDetails *tokenDetail `json:"output_token_details"`
}

type tokenDetail struct {
	TextTokens  int64 `json:"text_tokens"`
	AudioTokens int64 `json:"audio_tokens"`
	ImageTokens int64 `json:"image_tokens"`
}

func (u *rtUsage) toContract() contract.Usage {
	cu := contract.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if d := u.InputTokenDetails; d != nil {
		cu.CacheReadTokens = d.CachedTokens
		cu.InputAudioTokens, cu.InputImageTokens = d.AudioTokens, d.ImageTokens
		if c := d.CachedTokensDetails; c != nil {
			cu.InputAudioTokens -= c.AudioTokens
			cu.InputImageTokens -= c.ImageTokens
		}
		cu.InputAudioTokens, cu.InputImageTokens = max(cu.InputAudioTokens, 0), max(cu.InputImageTokens, 0)
	}
	if d := u.OutputTokenDetails; d != nil {
		cu.OutputAudioTokens = d.AudioTokens
	}
	return cu
}

type rtReceiver struct {
	call contract.Call
	msgs <-chan wsx.Msg
	st   *rtState

	text     map[string]string // 增量累加中的字幕文本，按 item_id
	refs     map[string]string // 回答条目 → 对应的用户条目
	lastUser string            // 最近一次提交的用户音频条目
	respUser string            // 当前 response 开始时的 lastUser
	lastErr  *errorEvent       // 最近一条 error 事件；之后服务端关连接时作为结束原因
}

func (r *rtReceiver) decode(m wsx.Msg) (rtEvent, error) {
	var ev rtEvent
	if m.Err != nil {
		return ev, closedError(m.Err, r.lastErr)
	}
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return ev, fmt.Errorf("openai: bad event: %w", err)
	}
	if ev.Type == "error" && ev.Error != nil && !ignorable(ev.Error) {
		r.lastErr = ev.Error
	}
	return ev, nil
}

func (r *rtReceiver) handshake(ctx context.Context, conn *websocket.Conn, update map[string]any) error {
	for {
		var m wsx.Msg
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-r.msgs:
			if !ok {
				return errors.New("openai: connection closed")
			}
			m = msg
		}
		ev, err := r.decode(m)
		if err != nil {
			return err
		}
		switch ev.Type {
		case "error": // 握手阶段的 error：会话配置被拒，致命
			if ev.Error != nil && !ignorable(ev.Error) {
				return fmt.Errorf("openai: %w", ev.Error.classify(0))
			}
		case "session.created":
			if err := writeJSON(ctx, conn, update); err != nil {
				return err
			}
		case "session.updated":
			return nil
		}
	}
}

func (r *rtReceiver) loop(ctx context.Context) error {
	inputDone := r.st.inputDone
	var drain <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-inputDone:
			if !r.st.active.Load() {
				return nil
			}
			inputDone, drain = nil, time.After(rtDrain)
		case <-drain:
			return nil // 输入早已结束，response 迟迟不完：不再等
		case m, ok := <-r.msgs:
			if !ok {
				return errors.New("openai: connection closed")
			}
			ev, err := r.decode(m)
			if err != nil {
				return err
			}
			if err := r.handle(ctx, ev); err != nil {
				return err
			}
			if drain != nil && !r.st.active.Load() {
				return nil
			}
		}
	}
}

func (r *rtReceiver) handle(ctx context.Context, ev rtEvent) error {
	out := r.call.Out
	switch ev.Type {
	case "error":
		// 可恢复（见 errors.go）：没有 response 在进行时，告诉订阅者这一轮失败了；有的话等它的 response.done。
		if ev.Error != nil && !ignorable(ev.Error) && !r.st.active.Load() {
			return out.Put(ctx, eventTurnEnd(ev.Error).Frame())
		}
	case "input_audio_buffer.committed":
		r.lastUser = ev.ItemID
	case "response.created":
		r.st.active.Store(true)
		r.respUser = r.lastUser

	case "response.output_audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(ev.Delta)
		if err != nil {
			return fmt.Errorf("openai: bad audio delta: %w", err)
		}
		return out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})
	case "response.output_text.delta":
		return out.Put(ctx, contract.Text(ev.Delta))

	// —— 回答 / 译文字幕 ——
	case "response.output_audio_transcript.delta":
		if _, seen := r.refs[ev.ItemID]; !seen {
			r.refs[ev.ItemID] = r.respUser
		}
		r.text[ev.ItemID] += ev.Delta
		return r.caption(ctx, contract.CaptionTarget, ev.ItemID, r.text[ev.ItemID], false)
	case "response.output_audio_transcript.done":
		err := r.caption(ctx, contract.CaptionTarget, ev.ItemID, ev.Transcript, true)
		delete(r.text, ev.ItemID)
		delete(r.refs, ev.ItemID)
		return err

	// —— 原文字幕 ——
	case "conversation.item.input_audio_transcription.delta":
		r.text[ev.ItemID] += ev.Delta
		return r.caption(ctx, contract.CaptionSource, ev.ItemID, r.text[ev.ItemID], false)
	case "conversation.item.input_audio_transcription.completed":
		delete(r.text, ev.ItemID)
		return r.caption(ctx, contract.CaptionSource, ev.ItemID, ev.Transcript, true)

	case "response.done":
		r.st.active.Store(false)
		if u := ev.Response.Usage; u != nil {
			r.call.Report(u.toContract())
		}
		return out.Put(ctx, responseTurnEnd(ev.Response.Status, ev.Response.StatusDetails).Frame())
	}
	return nil
}

func (r *rtReceiver) caption(ctx context.Context, role, id, text string, final bool) error {
	c := contract.Caption{Role: role, ID: id, Text: strings.TrimSpace(text), Final: final}
	if role == contract.CaptionTarget {
		c.Ref = r.refs[id]
	}
	return putCaptions(ctx, r.call.Out, []contract.Caption{c})
}
