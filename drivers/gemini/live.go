package gemini

// Gemini Live API：BidiGenerateContent WebSocket。**仅对照文档 / SDK，未真测。**
//
// 协议出处：
//   - 握手（地址、x-goog-api-key 头）和客户端消息：google-genai 3.7.0 live.py 的 AsyncLive.connect /
//     send_realtime_input / send_client_content，实际发出的录在 testdata/sdk_live.json、sdk_translate.json；
//   - 字段含义：https://ai.google.dev/api/live.md.txt（WebSockets API reference）；
//     翻译：https://ai.google.dev/gemini-api/docs/live-api/live-translate.md.txt；
//     服务端消息样例：google-genai 3.7.0 tests/live/test_live.py、test_live_response.py。
//
// 生命周期：连上 → 发 setup（模型、输出模态、音色、系统提示、双向转写、翻译配置）→ setupComplete（发 CtlReady）
// → realtimeInput.audio 持续送 16 kHz PCM（按 100 ms 一块，翻译文档的建议）；服务端自己断句（自动 VAD）。
// 输入结束发 realtimeInput.audioStreamEnd，等这一轮说完（turnComplete）或安静 drainIdle 再返回。
//
// 输入映射：
//
//	音频帧                  realtimeInput.audio（mimeType audio/pcm;rate=16000）
//	纯文本帧 / user 消息     realtimeInput.text（翻译模型不收文本，报 ErrBadInput）
//	assistant 消息          clientContent（role=model，turnComplete=false），用来补历史
//	system 消息             建连前收到的并进 setup.systemInstruction；建连后的发 contextUpdate
//	                        （文档说只有 gemini-4-live 支持会话中改系统提示，其余模型上游会报错）
//	CtlInterrupt            忽略：自动 VAD 下打断靠用户说话，协议里没有客户端取消当前回答的消息
//
// 输出映射：
//
//	modelTurn.parts[].inlineData   音频帧（24 kHz，mimeType 里的 rate 不是 24000 时报错）
//	modelTurn.parts[].text         纯文本增量帧（thought=true 的思考摘要不输出）
//	inputTranscription.text        原文字幕（Caption source）
//	outputTranscription.text       回答 / 译文字幕（Caption target）
//	usageMetadata                  用量
//	turnComplete                   这一轮有输出（或被打断、或带 turnCompleteReason）时发 contract.CtlTurnEnd：
//	                               收到过 interrupted → interrupted；否则按 turnCompleteReason（见 errors.go 的 turnEnd）
//
// 错误（errors.go）：握手被拒按 HTTP 状态码和 Google API 错误体（status 如 RESOURCE_EXHAUSTED）归成
// contract.UpstreamError；会话中服务端关连接时按关闭原因里的规范状态名、再按关闭码归类；
// 收到的消息是错误体（[SDK] live.py：认不出任何字段的消息当错误抛）时同样归类，致命。
//
// 转写只给追加的文本片段，没有句子 ID，所以字幕 ID 由 driver 编（src-N / tgt-N）：
// 对话模型一轮一条（turnComplete、interrupted、模型开始回答时收句），译文的 Ref 指向这一轮的原文；
// 翻译模型连续不分轮，按句末标点和静默分句（drivers/internal/caption），原文译文没有对应关系，Ref 留空。
//
// 没把握的地方：
//   - usageMetadata 是逐轮的还是会话累计的，文档没写（只说「Usage metadata about the response(s)」）。
//     按逐轮增量处理（Gemini Live 每轮都按整个上下文重新计 prompt token，promptTokenCount 本身就是这一轮的量）。
//     如果真测发现是累计值，要改成和 dashscope livetranslate 一样记上次值、报差额。
//   - inputTranscription / outputTranscription 的 text 是增量片段还是快照：文档没写明，官方例子都是逐条打印，
//     SDK 也不拼接；按增量处理（和社区实现一致），真测时核对。对话 / 翻译模型不用 interimInputTranscription；
//     转写模型（transcribe.go）按 live-transcribe 文档另一套语义处理：临时识别 + 每段定稿。
//   - 输出音频 24 kHz、输入 16 kHz 是文档写的；Spec 按此声明。
//   - 客户端消息的键：我们按官方 WebSocket 文档写 lowerCamelCase（realtimeInput、speechConfig.voiceConfig…）；
//     google-genai 实际发的是混写（顶层 realtime_input / client_content、speechConfig 里 voice_config…）。
//     protobuf JSON 解析两种都认，测试里统一大小写后逐项比对。
//   - Live 用哪些 WebSocket 关闭码、关闭原因怎么写，文档没写；归类规则见 errors.go 的 closeError（RFC 6455 含义 +
//     原因里的规范状态名），真测时核对。没有 turnComplete 的轮次（比如输入结束后安静超时）不发 turn_end。
//   - 翻译模型会不会发 turnComplete 不知道；发了就照样发 turn_end，不发就没有（网关按安静兜底）。
//   - goAway 后连接会被断开；没实现会话续接（sessionResumption），断了就报错结束，由调用方重连。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/caption"
	"github.com/w23x0/Vox/drivers/internal/wsx"
)

const (
	inRate  = 16000 // 文档：输入 16-bit PCM 16 kHz 单声道
	outRate = 24000 // 文档：输出 16-bit PCM 24 kHz 单声道
	// inChunk 是 100 ms 的字节数（翻译文档：Send audio in chunks of 100ms）。
	inChunk = inRate * 2 / 10
	// readLimit：单条消息的读上限，默认 32 KiB 对 base64 音频太小。
	readLimit = 8 << 20
	// captionIdle：翻译模型的原文 / 译文多久没有新片段就把当前句子定稿。
	captionIdle = 1500 * time.Millisecond
	// drainIdle / drainMax：输入结束后，安静多久就返回 / 最多等多久。
	drainIdle = 2 * time.Second
	drainMax  = 15 * time.Second
)

type liveModel struct {
	cfg       config
	key       string
	translate bool
	// transcribe：实时转写模型（transcribe.go），只出原文字幕。和 translate 互斥。
	transcribe bool
	// token 非空：用别的机器给的短期令牌连（token.go），key 为空。
	token string
}

func (m *liveModel) Spec() contract.Spec {
	if m.transcribe {
		return contract.Spec{
			Modes:       []contract.Mode{contract.Duplex},
			Description: contract.DescribeKnown(knownModels, m.cfg.Model),
			Input:       []contract.Kind{contract.KindAudio},
			Output:      []contract.Kind{contract.KindText},
			Transcribe:  transcribeAbility(m.cfg.Model),
			AudioIn:     &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: inRate, Channels: 1},
			Upstream:    m.cfg.upstream(),
		}
	}
	sp := contract.Spec{
		Modes:       []contract.Mode{contract.Duplex},
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindAudio, contract.KindText},
		Output:      []contract.Kind{contract.KindAudio, contract.KindText},
		AudioIn:     &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: inRate, Channels: 1},
		AudioOut:    &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: outRate, Channels: 1},
		Upstream:    m.cfg.upstream(),
	}
	if m.translate {
		sp.Input = []contract.Kind{contract.KindAudio}
		// 文档没给语种表；源语种只是转写的识别提示（languageCodes），任何 BCP-47 代码都能传。
		sp.LiveTranslate = &contract.LiveTranslate{AnySource: true, AutoSource: true}
	}
	return sp
}

// liveParams 是每次会话的调用参数。target_language / source_language / voice 和 dashscope livetranslate 同名。
type liveParams struct {
	Target       string `json:"target_language"`      // 只给翻译模型：目标语种（BCP-47）；空 = en（文档写的默认值）
	Echo         *bool  `json:"echo_target_language"` // 只给翻译模型：输入已是目标语种时是否照念
	Source       string `json:"source_language"`      // 原文转写的语种提示（languageCodes）；auto / 空 = 自动
	Voice        string `json:"voice"`                // 预置音色名；翻译模型不给时上游模仿说话人音色
	Instructions string `json:"instructions"`         // 系统提示（也可以用 system 消息帧）
	Modality     string `json:"modality"`             // audio（默认）/ text；翻译模型只收 audio，转写模型只收 text
	// 只给转写模型（contract.Transcribe 的统一参数，见 transcribe.go）
	Vocabulary []string `json:"vocabulary"`
	Diarize    bool     `json:"diarize"`
}

func (m *liveModel) wsURL() string {
	method := "BidiGenerateContent"
	if m.token != "" {
		method = "BidiGenerateContentConstrained" // 短期令牌只能连这个方法（见 token.go）
	}
	return wsx.HTTPToWS(m.cfg.Endpoint) + "/ws/google.ai.generativelanguage." + m.cfg.APIVersion + ".GenerativeService." + method
}

// authHeader：长期密钥用 x-goog-api-key；短期令牌用 Authorization: Token <令牌>（见 token.go）。
func (m *liveModel) authHeader() http.Header {
	if m.token != "" {
		return http.Header{"Authorization": {"Token " + m.token}}
	}
	return http.Header{"X-Goog-Api-Key": {m.key}}
}

// setup 构造第一条消息。形状对照 testdata/sdk_*.json 里 google-genai 发出的 setup（键统一成 lowerCamelCase）。
func (m *liveModel) setup(p liveParams, instructions string) (map[string]any, error) {
	if m.transcribe {
		return m.transcribeSetup(p, instructions)
	}
	if len(p.Vocabulary) > 0 || p.Diarize {
		return nil, fmt.Errorf("%w: gemini: %s 不是转写模型，不收 vocabulary / diarize", contract.ErrBadInput, m.cfg.Model)
	}
	modality := strings.ToUpper(p.Modality)
	switch modality {
	case "":
		modality = "AUDIO"
	case "AUDIO", "TEXT":
	default:
		return nil, fmt.Errorf("%w: gemini: modality must be audio or text, got %q", contract.ErrBadInput, p.Modality)
	}
	gen := map[string]any{"responseModalities": []string{modality}}
	if p.Voice != "" {
		gen["speechConfig"] = map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": p.Voice}}}
	}
	if m.translate && modality != "AUDIO" {
		// 翻译文档（live-translate.md）和模型页只给了 responseModalities ["AUDIO"]，输出写的是「译音 + 转写」，
		// 没说能只出文字；不确定上游接不接，宁可报错也不让调用方以为省掉了译音。
		return nil, fmt.Errorf("%w: gemini: %s 只能输出译音（文档没有只出文字的用法），不收 modality=%q", contract.ErrBadInput, m.cfg.Model, p.Modality)
	}
	if m.translate {
		target := p.Target
		if target == "" {
			target = "en"
		}
		tc := map[string]any{"targetLanguageCode": target}
		if p.Echo != nil {
			tc["echoTargetLanguage"] = *p.Echo
		}
		gen["translationConfig"] = tc
	} else if p.Target != "" || p.Echo != nil {
		return nil, fmt.Errorf("%w: gemini: %s 不是翻译模型，不收 target_language / echo_target_language", contract.ErrBadInput, m.cfg.Model)
	}
	inT := map[string]any{}
	if p.Source != "" && p.Source != "auto" {
		inT["languageCodes"] = []string{p.Source}
	}
	s := map[string]any{
		"model":                    "models/" + m.cfg.Model,
		"generationConfig":         gen,
		"inputAudioTranscription":  inT,
		"outputAudioTranscription": map[string]any{},
	}
	if instructions != "" {
		s["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": instructions}}, "role": "user"}
	}
	return map[string]any{"setup": s}, nil
}

func (m *liveModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode != contract.Duplex {
		return contract.ErrUnsupported
	}
	var p liveParams
	if len(c.Params) > 0 {
		if err := json.Unmarshal(c.Params, &p); err != nil {
			return fmt.Errorf("%w: gemini: bad params: %v", contract.ErrBadInput, err)
		}
	}
	if _, err := m.setup(p, ""); err != nil { // 先校验参数，别为坏参数白建一次连接
		return err
	}

	conn, resp, err := websocket.Dial(ctx, m.wsURL(), &websocket.DialOptions{
		// 和 google-genai 一样用 x-goog-api-key 头（官方文档的例子把 key 放在 ?key= 查询串里，
		// 那样密钥会出现在 URL 和各种日志里，不用）。短期令牌同理用请求头，不放进查询串。
		HTTPHeader: m.authHeader(),
	})
	if err != nil {
		return dialError(err, resp)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimit)

	// 系统提示只能放进 setup（除 gemini-4-live 外）。调用方惯例是会话一开就送 system 消息帧（兼容网关就这么做），
	// 拨号这段时间里它们已经在 In 里了：把排在最前面的 system 帧收进 setup，遇到第一个别的帧就停，保持顺序。
	instructions := []string{}
	if p.Instructions != "" {
		instructions = append(instructions, p.Instructions)
	}
	pending, inClosed := drainLeadingSystem(c.In, &instructions)
	setup, err := m.setup(p, strings.Join(instructions, "\n\n"))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	r := newReceiver(c, wsx.Pump(ctx, conn), m.translate)
	r.transcribe = m.transcribe
	if err := writeJSON(ctx, conn, setup); err != nil {
		return err
	}
	if err := r.waitSetup(ctx); err != nil {
		return err
	}
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	s := &sender{conn: conn, translate: m.translate, transcribe: m.transcribe, inputDone: make(chan struct{})}
	go func() {
		if err := s.run(ctx, pending, inClosed, c.In); err != nil {
			cancel(err)
		}
	}()
	err = r.loop(ctx, s.inputDone)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		return cause
	}
	return err
}

// drainLeadingSystem 不阻塞地取走 In 最前面的 system 消息帧，文本追加到 instructions。
// 返回取出来但不是 system 的那一帧（要原样发出去），以及 In 是否已关闭。
func drainLeadingSystem(in <-chan contract.Frame, instructions *[]string) (pending []contract.Frame, closed bool) {
	for {
		select {
		case f, ok := <-in:
			if !ok {
				return pending, true
			}
			if f.Kind == contract.KindText && f.Codec == contract.CodecMessage {
				if msg, text, err := decodeMessage(f.Data); err == nil && msg.Role == contract.RoleSystem {
					*instructions = append(*instructions, text)
					continue
				}
			}
			return []contract.Frame{f}, false
		default:
			return nil, false
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("gemini: send: %w", err)
	}
	return nil
}

// —— 发送 ——

type sender struct {
	conn       *websocket.Conn
	translate  bool
	transcribe bool
	audio      []byte
	inputDone  chan struct{} // 输入结束（audioStreamEnd 已发）时关闭
}

func (s *sender) run(ctx context.Context, pending []contract.Frame, inClosed bool, in <-chan contract.Frame) error {
	for _, f := range pending {
		if err := s.frame(ctx, f); err != nil {
			return err
		}
	}
	if inClosed {
		return s.finish(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case f, ok := <-in:
			if !ok {
				return s.finish(ctx)
			}
			if err := s.frame(ctx, f); err != nil {
				return err
			}
		}
	}
}

func (s *sender) finish(ctx context.Context) error {
	if err := s.flushAudio(ctx); err != nil {
		return err
	}
	err := writeJSON(ctx, s.conn, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}})
	close(s.inputDone)
	return err
}

func (s *sender) flushAudio(ctx context.Context) error {
	if len(s.audio) == 0 {
		return nil
	}
	ev := map[string]any{"realtimeInput": map[string]any{"audio": map[string]any{
		"data": base64.StdEncoding.EncodeToString(s.audio), "mimeType": "audio/pcm;rate=" + strconv.Itoa(inRate),
	}}}
	s.audio = s.audio[:0]
	return writeJSON(ctx, s.conn, ev)
}

func (s *sender) frame(ctx context.Context, f contract.Frame) error {
	switch {
	case f.Kind == contract.KindAudio:
		if f.Codec != contract.CodecPCM16 {
			return fmt.Errorf("%w: gemini: wants %s audio, got %q", contract.ErrBadInput, contract.CodecPCM16, f.Codec)
		}
		s.audio = append(s.audio, f.Data...)
		if len(s.audio) >= inChunk {
			return s.flushAudio(ctx)
		}
		return nil
	case f.Kind == contract.KindText && (f.Codec == contract.CodecText || f.Codec == ""):
		return s.text(ctx, contract.RoleUser, string(f.Data))
	case f.Kind == contract.KindText && f.Codec == contract.CodecMessage:
		msg, text, err := decodeMessage(f.Data)
		if err != nil {
			return err
		}
		return s.text(ctx, msg.Role, text)
	}
	return nil // CtlInterrupt 等：见文件头
}

func (s *sender) text(ctx context.Context, role, text string) error {
	if s.transcribe {
		return fmt.Errorf("%w: gemini: transcription models accept audio only (live-transcribe docs: raw PCM audio input)", contract.ErrBadInput)
	}
	if err := s.flushAudio(ctx); err != nil { // 先把攒着的音频发掉，保持先后
		return err
	}
	var ev map[string]any
	switch role {
	case contract.RoleUser:
		if s.translate {
			return fmt.Errorf("%w: gemini: translation models accept audio only (live-translate docs: text input is not supported)", contract.ErrBadInput)
		}
		ev = map[string]any{"realtimeInput": map[string]any{"text": text}}
	case contract.RoleAssistant:
		ev = map[string]any{"clientContent": map[string]any{
			"turns": []map[string]any{{"parts": []map[string]any{{"text": text}}, "role": "model"}}, "turnComplete": false,
		}}
	case contract.RoleSystem:
		ev = map[string]any{"contextUpdate": map[string]any{"systemInstruction": map[string]any{"parts": []map[string]any{{"text": text}}}}}
	}
	return writeJSON(ctx, s.conn, ev)
}

// decodeMessage 解析 message 帧，取出纯文本。只认 system / user / assistant 和文本片段。
func decodeMessage(data []byte) (contract.Message, string, error) {
	var m contract.Message
	if err := json.Unmarshal(data, &m); err != nil {
		return m, "", fmt.Errorf("%w: gemini: bad message frame: %v", contract.ErrBadInput, err)
	}
	switch m.Role {
	case contract.RoleSystem, contract.RoleUser, contract.RoleAssistant:
	default:
		return m, "", fmt.Errorf("%w: gemini: role %q not supported", contract.ErrBadInput, m.Role)
	}
	var sb strings.Builder
	for _, p := range m.Content {
		if p.Type != contract.PartText {
			return m, "", fmt.Errorf("%w: gemini: content part type %q not supported", contract.ErrBadInput, p.Type)
		}
		sb.WriteString(p.Text)
	}
	return m, sb.String(), nil
}

// —— 接收 ——

// serverMsg 是 BidiGenerateContentServerMessage 里用到的字段（lowerCamelCase，见 google-genai 测试样例）。
type serverMsg struct {
	SetupComplete *json.RawMessage `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text       string      `json:"text"`
				Thought    bool        `json:"thought"`
				InlineData *inlineData `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		TurnComplete        bool           `json:"turnComplete"`
		TurnCompleteReason  string         `json:"turnCompleteReason"`
		Interrupted         bool           `json:"interrupted"`
		InputTranscription  *transcription `json:"inputTranscription"`
		OutputTranscription *transcription `json:"outputTranscription"`
		// InterimInputTranscription：说话时不断更新的临时识别（只有转写模型用，见 transcribe.go）
		InterimInputTranscription *transcription `json:"interimInputTranscription"`
	} `json:"serverContent"`
	UsageMetadata *usageMetadata `json:"usageMetadata"`
	GoAway        *struct {
		TimeLeft string `json:"timeLeft"`
	} `json:"goAway"`
}

type inlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type transcription struct {
	Text     string `json:"text"`
	Finished bool   `json:"finished"`
}

// usageMetadata 是 LiveUsageMetadata（https://ai.google.dev/api/live.md.txt#LiveUsageMetadata）。
// promptTokenCount 含缓存部分；thoughtsTokenCount 不在 responseTokenCount 里
// （totalTokenCount = prompt + response + toolUsePrompt + thoughts）。
type usageMetadata struct {
	PromptTokenCount        int64           `json:"promptTokenCount"`
	CachedContentTokenCount int64           `json:"cachedContentTokenCount"`
	ResponseTokenCount      int64           `json:"responseTokenCount"`
	ToolUsePromptTokenCount int64           `json:"toolUsePromptTokenCount"`
	ThoughtsTokenCount      int64           `json:"thoughtsTokenCount"`
	PromptTokensDetails     []modalityCount `json:"promptTokensDetails"`
	CacheTokensDetails      []modalityCount `json:"cacheTokensDetails"`
	ResponseTokensDetails   []modalityCount `json:"responseTokensDetails"`
}

type modalityCount struct {
	Modality   string `json:"modality"`
	TokenCount int64  `json:"tokenCount"`
}

func count(ds []modalityCount, modalities ...string) int64 {
	var n int64
	for _, d := range ds {
		for _, m := range modalities {
			if d.Modality == m {
				n += d.TokenCount
			}
		}
	}
	return n
}

// toContract 换算成契约用量。契约要求细分互不重叠，所以缓存部分从音频 / 图片细分里扣掉。
// 视频帧按图片 token 计（契约的 InputImageTokens 注明含视频帧）。
func (u *usageMetadata) toContract() contract.Usage {
	cu := contract.Usage{
		InputTokens:     u.PromptTokenCount + u.ToolUsePromptTokenCount,
		OutputTokens:    u.ResponseTokenCount + u.ThoughtsTokenCount,
		CacheReadTokens: u.CachedContentTokenCount,
		ReasoningTokens: u.ThoughtsTokenCount,
	}
	cu.InputAudioTokens = max(count(u.PromptTokensDetails, "AUDIO")-count(u.CacheTokensDetails, "AUDIO"), 0)
	cu.InputImageTokens = max(count(u.PromptTokensDetails, "IMAGE", "VIDEO")-count(u.CacheTokensDetails, "IMAGE", "VIDEO"), 0)
	cu.OutputAudioTokens = count(u.ResponseTokensDetails, "AUDIO")
	return cu
}

type receiver struct {
	call      contract.Call
	msgs      <-chan wsx.Msg
	translate bool
	src, tgt  *caption.Segmenter
	lastSrc   string // 对话模型：最近一条原文字幕的 ID，给译文当 Ref
	inTurn    bool   // 模型这一轮已经开始输出
	goAway    string

	transcribe bool      // 转写模型：字幕按临时 / 定稿识别出（transcribe.go），不走 src / tgt 分句
	tx         txCaption // 转写模型当前这一句

	// 这一轮（上一个 turnComplete 之后）见过的东西，决定 turnComplete 时发不发 turn_end、报什么原因。
	turnOutput      bool // 有模型输出（modelTurn / outputTranscription）
	turnInterrupted bool // 收到过 interrupted
}

func newReceiver(c contract.Call, msgs <-chan wsx.Msg, translate bool) *receiver {
	r := &receiver{call: c, msgs: msgs, translate: translate,
		src: caption.New(contract.CaptionSource, "src", translate),
		tgt: caption.New(contract.CaptionTarget, "tgt", translate),
	}
	if !translate {
		r.tgt.Ref = func() string { return r.lastSrc }
	}
	return r
}

func (r *receiver) decode(m wsx.Msg) (serverMsg, error) {
	var sm serverMsg
	if m.Err != nil {
		return sm, readError(m.Err, r.goAway)
	}
	if err := json.Unmarshal(m.Data, &sm); err != nil {
		return sm, fmt.Errorf("gemini: bad message: %w", err)
	}
	if sm.SetupComplete == nil && sm.ServerContent == nil && sm.UsageMetadata == nil && sm.GoAway == nil {
		// [SDK] live.py _receive：认不出任何字段的消息当错误体（APIError）。我们只在它确实像错误体
		// （有 status / message / code）时才当错误，免得把以后新增的消息类型（toolCall 等我们不用的）误判成错误。
		if _, _, _, _, ok := errorBody(m.Data); ok {
			return sm, fmt.Errorf("gemini: %w", bodyError(0, m.Data))
		}
	}
	return sm, nil
}

func (r *receiver) waitSetup(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m, ok := <-r.msgs:
			if !ok {
				return errors.New("gemini: connection closed before setupComplete")
			}
			sm, err := r.decode(m)
			if err != nil {
				return err
			}
			if sm.SetupComplete != nil {
				return nil
			}
		}
	}
}

func (r *receiver) loop(ctx context.Context, inputDone <-chan struct{}) error {
	var idle, quiet, hardStop <-chan time.Time
	var idleTimer *time.Timer
	resetIdle := func() {
		if !r.translate {
			return
		}
		if idleTimer == nil {
			idleTimer = time.NewTimer(captionIdle)
		} else {
			idleTimer.Reset(captionIdle)
		}
		idle = idleTimer.C
	}
	draining := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-inputDone:
			inputDone, draining = nil, true
			quiet, hardStop = time.After(drainIdle), time.After(drainMax)
		case <-quiet:
			return r.finish(ctx)
		case <-hardStop:
			return r.finish(ctx)
		case <-idle:
			idle = nil
			if err := r.emit(ctx, append(r.src.Break(), r.tgt.Break()...)); err != nil {
				return err
			}
		case m, ok := <-r.msgs:
			if !ok {
				return errors.New("gemini: connection closed")
			}
			sm, err := r.decode(m)
			if err != nil {
				return err
			}
			turnDone, captioned, err := r.handle(ctx, sm)
			if err != nil {
				return err
			}
			if captioned {
				resetIdle()
			}
			if draining {
				if turnDone {
					return r.finish(ctx)
				}
				quiet = time.After(drainIdle)
			}
		}
	}
}

// finish 在正常结束前把没收尾的字幕定稿。
func (r *receiver) finish(ctx context.Context) error {
	if r.transcribe {
		return r.emit(ctx, r.tx.close())
	}
	return r.emit(ctx, append(r.src.Break(), r.tgt.Break()...))
}

// handle 处理一条服务端消息。turnDone = 收到 turnComplete；captioned = 有新的转写片段。
func (r *receiver) handle(ctx context.Context, sm serverMsg) (turnDone, captioned bool, err error) {
	if sm.UsageMetadata != nil {
		r.call.Report(sm.UsageMetadata.toContract())
	}
	if sm.GoAway != nil {
		r.goAway = sm.GoAway.TimeLeft
	}
	sc := sm.ServerContent
	if sc == nil {
		return false, false, nil
	}
	if r.transcribe {
		return r.handleTranscribe(ctx, sc.InterimInputTranscription, sc.InputTranscription, sc.TurnComplete)
	}
	var caps []contract.Caption
	if t := sc.InputTranscription; t != nil {
		if t.Text != "" {
			caps = append(caps, r.src.Append(t.Text)...)
			captioned = true
		}
		if t.Finished {
			caps = append(caps, r.src.Break()...)
		}
	}
	if sc.ModelTurn != nil || sc.OutputTranscription != nil {
		r.turnOutput = true
	}
	if sc.Interrupted {
		r.turnInterrupted = true
	}
	if !r.translate && !r.inTurn && (sc.ModelTurn != nil || sc.OutputTranscription != nil) {
		r.inTurn = true
		caps = append(caps, r.src.Break()...) // 模型开口了：用户这一句说完了
	}
	r.noteSource(caps)
	if t := sc.OutputTranscription; t != nil && t.Text != "" {
		caps = append(caps, r.tgt.Append(t.Text)...)
		captioned = true
	}
	if sc.Interrupted {
		caps = append(caps, r.tgt.Break()...)
	}
	if sc.TurnComplete {
		caps = append(caps, r.src.Break()...)
		caps = append(caps, r.tgt.Break()...)
		r.inTurn = false
	}
	if err := r.emit(ctx, caps); err != nil {
		return false, false, err
	}
	if mt := sc.ModelTurn; mt != nil {
		for _, part := range mt.Parts {
			if err := r.part(ctx, part.Text, part.Thought, part.InlineData); err != nil {
				return false, false, err
			}
		}
	}
	if sc.TurnComplete {
		// turnComplete 可以和这一轮最后的 modelTurn 同在一条消息里，所以 turn_end 放在内容之后发。
		// 没有任何输出、也没被打断、也没给原因的 turnComplete（比如对 audioStreamEnd 的空回应）不算一轮。
		if r.turnOutput || r.turnInterrupted || sc.TurnCompleteReason != "" {
			if err := r.call.Out.Put(ctx, turnEnd(r.turnInterrupted, sc.TurnCompleteReason).Frame()); err != nil {
				return false, false, err
			}
		}
		r.turnOutput, r.turnInterrupted = false, false
	}
	return sc.TurnComplete, captioned, nil
}

func (r *receiver) noteSource(caps []contract.Caption) {
	for _, c := range caps {
		if c.Role == contract.CaptionSource {
			r.lastSrc = c.ID
		}
	}
}

func (r *receiver) part(ctx context.Context, text string, thought bool, data *inlineData) error {
	out := r.call.Out
	if data != nil {
		if err := checkAudioMime(data.MimeType); err != nil {
			return err
		}
		pcm, err := base64.StdEncoding.DecodeString(data.Data)
		if err != nil {
			return fmt.Errorf("gemini: bad audio data: %w", err)
		}
		return out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})
	}
	if text != "" && !thought {
		return out.Put(ctx, contract.Text(text))
	}
	return nil
}

// checkAudioMime 确认输出音频是 24 kHz PCM（如 "audio/pcm;rate=24000"）。没写 rate 时按文档的 24 kHz 算。
func checkAudioMime(mt string) error {
	media, params, err := mime.ParseMediaType(mt)
	if err != nil || media != "audio/pcm" {
		return fmt.Errorf("gemini: unexpected output audio type %q", mt)
	}
	if rate := params["rate"]; rate != "" && rate != strconv.Itoa(outRate) {
		return fmt.Errorf("gemini: unexpected output audio rate %s (want %d)", rate, outRate)
	}
	return nil
}

func (r *receiver) emit(ctx context.Context, cs []contract.Caption) error {
	r.noteSource(cs)
	for _, c := range cs {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err := r.call.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
			return err
		}
	}
	return nil
}
