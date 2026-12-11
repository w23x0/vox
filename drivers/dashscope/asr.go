package dashscope

// 语音识别（ASR）。
//
// **真测过的只有 qwen-audio-3.1-asr-flash**（dashscope 接口、Unary，2026-12-11，北京站密钥；
// 经 /v1/realtime?intent=transcription 手动提交一段 2.2 秒真人声，识别正确，用量按 token 回来；
// 再试过 source_language → language_hints、vocabulary → 即时热词、diarize → 说话人分离，见 gateway/compatgw/live_dashscope_test.go）。
// 其余接口（openai / ws / realtime / filetrans）和别的模型仍然只和官方 SDK、官方文档样例、
// 以及 w23x0/dictate 的 src/asr/（当查漏清单）对过，没有连过真服务（qwen3-asr 系账号欠费，打不通）。
//
// 出处：
//
//	SDK   dashscope-sdk-python v2.1.5，commit 6ecd574b90d3e02a2de3710032616d956fe14733（2026-12-04）
//	文档  百炼「Qwen-ASR API 参考」「Qwen-ASR-Realtime 客户端事件 / 服务端事件」（2026-12 抓取）
//	      千问平台「Qwen-Audio-ASR HTTP API」「Qwen-Audio-ASR-Streaming 客户端事件」「提升识别准确率」
//	      （https://platform.qianwenai.com/docs/api-reference/speech-recognition/qwen-audio-asr/http-api.md 等，2026-12-11 取）
//
// 五种接口，按模型名分（配置里 asr_api 可以强制指定）：
//
//	asr_api    模型                                   接口
//	openai     qwen3-asr-flash                         {endpoint}/compatible-mode/v1/chat/completions，input_audio 数据 URL + asr_options（文档）
//	dashscope  qwen-audio-3.x-asr-flash                /api/v1/services/aigc/multimodal-generation/generation，X-DashScope-SSE: disable。
//	                                                   qwen3-asr 系：content [{"audio": 数据 URL}] + parameters.asr_options（文档）；
//	                                                   qwen-audio-3.x：input_audio + parameters.format/sample_rate、language_hints、
//	                                                   vocabulary、speaker_diarization_enabled（Qwen-Audio-ASR HTTP API 文档；3.1 真测）
//	ws         …-streaming、…-message、paraformer-realtime-*、fun-asr…-realtime
//	                                                   wss://{host}/api-ws/v1/inference，run-task / finish-task（SDK transport/ws.py、resources/audio/asr.py）
//	realtime   qwen3-asr-flash-realtime                wss://{host}/api-ws/v1/realtime?model=…，session.update / input_audio_buffer.append /
//	                                                   session.finish（文档「Qwen-ASR-Realtime」；SDK resources/audio/realtime.py）。
//	                                                   注意 dictate 把它归到 run-task，文档和 SDK 都说是 Realtime 协议，这里按文档。
//	filetrans  …-filetrans                             取上传凭证 → OSS 表单上传 → /api/v1/services/audio/asr/transcription（异步）→ 轮询 /api/v1/tasks/{id}
//	                                                   → 下载 transcription_url（SDK resources/_oss_upload.py、resources/_jobs.py；文档）
//
// 输入：16 kHz 单声道 PCM16 音频帧（Spec.AudioIn 声明，网关负责重采样）。整段类接口（openai / dashscope / filetrans）
// 把收到的音频包成 WAV 一次送出，只支持 Unary；流式接口（ws / realtime）支持 Duplex（边说边出字幕）和 Unary（送完出全文）。
// 输出：Unary 是一个纯文本帧（全文）+ turn_end；Duplex 是原文字幕快照（contract.Caption，role=source，同一句同一 ID，句末 final）。
// 调用参数：{"language":"zh","enable_itn":true,"vocabulary":["…"],"diarize":true}，都可省；source_language 是 language 的别名
// （contract.Transcribe 的统一名字，/v1/realtime 开原文识别时网关也给这个）。vocabulary / diarize 只给声明了对应能力的模型
// （见 asrAbility），enable_itn 只给 openai / dashscope 接口的 qwen3-asr 和 filetrans。不认识、不适用的参数报错。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsx"
)

// 识别接口。
const (
	asrOpenAI    = "openai"
	asrDashScope = "dashscope"
	asrWS        = "ws"
	asrRealtime  = "realtime"
	asrFiletrans = "filetrans"
)

const (
	asrRate        = 16000
	asrReadLimit   = 1 << 20
	asrPollStart   = 500 * time.Millisecond
	asrPollMax     = 2 * time.Second
	asrMaxAudio    = 64 << 20 // 整段接口攒音频的上限（16 kHz 单声道约 35 分钟），防止输入不关时内存涨爆
	asrResultLimit = 16 << 20
)

// isASRModel 判断模型名是不是识别模型（配置没写 asr_api 时用）。
func isASRModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "asr") || strings.HasPrefix(m, "paraformer")
}

// asrStyle 从模型名推断接口；推断不出来时报错，让用户在配置里写 asr_api，不瞎猜。
func asrStyle(model, forced string) (string, error) {
	switch forced {
	case asrOpenAI, asrDashScope, asrWS, asrRealtime, asrFiletrans:
		return forced, nil
	case "":
	default:
		return "", fmt.Errorf("dashscope: unknown asr_api %q (want openai, dashscope, ws, realtime or filetrans)", forced)
	}
	m := strings.ToLower(model)
	switch {
	case strings.HasPrefix(m, "qwen3-asr") && strings.Contains(m, "realtime"):
		return asrRealtime, nil
	case strings.Contains(m, "filetrans"):
		return asrFiletrans, nil
	case strings.HasSuffix(m, "-streaming"), strings.HasSuffix(m, "-message"),
		strings.HasPrefix(m, "paraformer-realtime"), strings.HasPrefix(m, "fun-asr") && strings.Contains(m, "realtime"):
		return asrWS, nil
	case strings.HasPrefix(m, "qwen-audio-3"):
		return asrDashScope, nil
	case m == "qwen3-asr-flash" || strings.HasPrefix(m, "qwen3-asr-flash-20"):
		return asrOpenAI, nil
	}
	return "", fmt.Errorf("dashscope: cannot tell which recognition API %q uses; set asr_api in the profile config (openai, dashscope, ws, realtime or filetrans)", model)
}

type asrModel struct {
	cfg   config
	key   string
	style string
	http  *http.Client
}

func newASRModel(c config, key string) (contract.Model, error) {
	style, err := asrStyle(c.Model, c.ASRAPI)
	if err != nil {
		return nil, err
	}
	return &asrModel{cfg: c, key: key, style: style, http: &http.Client{}}, nil
}

func (m *asrModel) streaming() bool { return m.style == asrWS || m.style == asrRealtime }

func (m *asrModel) Spec() contract.Spec {
	modes := []contract.Mode{contract.Unary}
	if m.streaming() {
		modes = append(modes, contract.Duplex)
	}
	return contract.Spec{
		Modes:       modes,
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindAudio},
		Output:      []contract.Kind{contract.KindText},
		Transcribe:  m.ability(),
		AudioIn:     &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: asrRate, Channels: 1},
		Upstream:    m.cfg.upstream(),
	}
}

// 语种表：千问平台「Qwen-Audio-ASR HTTP API」「Qwen-Audio-ASR-Streaming 客户端事件」的「支持的语言代码」（2026-12-11 取）。
// 两边的基础表相同（30 种）；qwen-audio-3.1-asr-flash（非流式）另外多 29 种。
var qwenAudioLangs = []string{
	"zh", "en", "ja", "ko", "vi", "th", "id", "ms", "tl", "hi", "ar", "fr", "de", "es", "pt",
	"ru", "it", "nl", "sv", "da", "fi", "no", "el", "pl", "cs", "hu", "ro", "bg", "hr", "sk",
}

var qwenAudio31Langs = append(slices.Clip(qwenAudioLangs),
	"tr", "fa", "mr", "ml", "ne", "ky", "az", "ka", "hy", "sl", "sq", "et", "lv", "lt", "ca",
	"eu", "gl", "or", "dv", "as", "kmr", "tig", "fy", "ba", "be", "tt", "ia", "mhr", "tok")

// qwenAudioVocab：即时热词和预编译热词合并后最多 2000 个（超过时服务端随机选 2000 个，所以这里超过就报错，不让它悄悄丢词）。
const qwenAudioVocab = 2000

// vocabWeight 是 vocabulary 里每个词的权重：文档「调整热词权重」建议从 4 起调（范围 1～5，50 是超级热词）。
const vocabWeight = 4

// ability 是这个模型声明的识别能力。只有文档写清楚的模型才列语种表、热词、说话人分离；
// 别的识别模型（qwen3-asr、paraformer、fun-asr……）只声明「能识别、可以给语种提示（任意代码）、不给就自动」。
func (m *asrModel) ability() *contract.Transcribe {
	name := strings.ToLower(m.cfg.Model)
	switch {
	case m.style == asrDashScope && strings.HasPrefix(name, "qwen-audio-3.1-"):
		return &contract.Transcribe{Languages: qwenAudio31Langs, AutoLanguage: true, Diarize: true, Vocabulary: qwenAudioVocab}
	case m.style == asrDashScope && strings.HasPrefix(name, "qwen-audio-3.0-"),
		m.style == asrWS && strings.HasPrefix(name, "qwen-audio-3.") && strings.HasSuffix(name, "-streaming"):
		return &contract.Transcribe{Languages: qwenAudioLangs, AutoLanguage: true, Vocabulary: qwenAudioVocab}
	}
	return &contract.Transcribe{AnyLanguage: true, AutoLanguage: true}
}

// qwenAudio：qwen-audio-3.x 系（参数形状按千问平台的 Qwen-Audio-ASR 文档，不是 qwen3-asr 的 asr_options）。
func (m *asrModel) qwenAudio() bool {
	return strings.HasPrefix(strings.ToLower(m.cfg.Model), "qwen-audio-3")
}

type asrParams struct {
	Language   string   `json:"language"`
	EnableITN  *bool    `json:"enable_itn"`
	Vocabulary []string `json:"vocabulary"`
	Diarize    bool     `json:"diarize"`
}

func parseASRParams(raw json.RawMessage) (asrParams, error) {
	var p struct {
		asrParams
		Source string `json:"source_language"`
	}
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return asrParams{}, fmt.Errorf("%w: dashscope: bad params (known: source_language/language, vocabulary, diarize, enable_itn): %v", contract.ErrBadInput, err)
		}
	}
	if p.Source == "auto" {
		p.Source = ""
	}
	if p.Source != "" {
		if p.Language != "" && p.Language != p.Source {
			return asrParams{}, fmt.Errorf("%w: dashscope: language and source_language disagree", contract.ErrBadInput)
		}
		p.Language = p.Source
	}
	return p.asrParams, nil
}

func (m *asrModel) Run(ctx context.Context, c contract.Call) error {
	switch c.Mode {
	case contract.Unary:
	case contract.Duplex:
		if !m.streaming() {
			return contract.ErrUnsupported
		}
	default:
		return contract.ErrUnsupported
	}
	p, err := parseASRParams(c.Params)
	if err != nil {
		return err
	}
	if err := m.checkParams(p); err != nil {
		return err
	}
	switch m.style {
	case asrWS:
		return m.runTask(ctx, c, p)
	case asrRealtime:
		return m.runRealtime(ctx, c, p)
	}
	pcm, err := collectPCM(ctx, c.In)
	if err != nil {
		return err
	}
	wav := wavFile(pcm, asrRate)
	var text string
	switch m.style {
	case asrOpenAI:
		text, err = m.compatible(ctx, c, wav, p)
	case asrDashScope:
		text, err = m.multimodal(ctx, c, wav, p)
	case asrFiletrans:
		text, err = m.filetrans(ctx, c, wav, p)
	}
	if err != nil {
		return err
	}
	if err := c.Out.Put(ctx, contract.Text(text)); err != nil {
		return err
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

// checkParams 拒绝这个模型 / 接口不支持的参数（不能悄悄丢）。
func (m *asrModel) checkParams(p asrParams) error {
	ab := m.ability()
	switch {
	case p.EnableITN != nil && (m.style == asrWS || m.style == asrRealtime || m.style == asrDashScope && m.qwenAudio()):
		// qwen-audio-3.x 的同步接口文档里没有 enable_itn（它自己做文本规范化）
		return fmt.Errorf("%w: dashscope: enable_itn is not supported by %s (%s API)", contract.ErrBadInput, m.cfg.Model, m.style)
	case len(p.Vocabulary) > 0 && ab.Vocabulary == 0:
		return fmt.Errorf("%w: dashscope: %s does not take a vocabulary", contract.ErrBadInput, m.cfg.Model)
	case len(p.Vocabulary) > ab.Vocabulary:
		return fmt.Errorf("%w: dashscope: vocabulary has %d terms, %s takes at most %d", contract.ErrBadInput, len(p.Vocabulary), m.cfg.Model, ab.Vocabulary)
	case p.Diarize && !ab.Diarize:
		return fmt.Errorf("%w: dashscope: %s cannot tell speakers apart (diarize)", contract.ErrBadInput, m.cfg.Model)
	case p.Diarize && p.Language != "":
		// 文档：开启说话人分离后 language_hints 不生效，与其悄悄不按语种识别，不如报错
		return fmt.Errorf("%w: dashscope: %s ignores the language when diarize is on; drop source_language or diarize", contract.ErrBadInput, m.cfg.Model)
	}
	for _, w := range p.Vocabulary {
		if strings.TrimSpace(w) == "" {
			return fmt.Errorf("%w: dashscope: empty vocabulary term", contract.ErrBadInput)
		}
	}
	return nil
}

// vocabMap 把词表换成即时热词对象（词 → 权重）。
func vocabMap(words []string) map[string]int {
	v := make(map[string]int, len(words))
	for _, w := range words {
		v[w] = vocabWeight
	}
	return v
}

// ---------- 输入 ----------

// audioFrame 检查一个输入帧：PCM16 音频返回数据；控制帧跳过；文本、图片、别的编码报错（识别模型听不懂，悄悄丢会让结果缺一块）。
func audioFrame(f contract.Frame) ([]byte, bool, error) {
	switch {
	case f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16:
		return f.Data, true, nil
	case f.Kind == contract.KindControl:
		return nil, false, nil
	case f.Kind == contract.KindAudio:
		return nil, false, fmt.Errorf("%w: dashscope: audio codec %q not supported (send 16 kHz mono pcm16)", contract.ErrBadInput, f.Codec)
	default:
		return nil, false, fmt.Errorf("%w: dashscope: recognition models take audio only, got a %s frame", contract.ErrBadInput, f.Kind)
	}
}

func collectPCM(ctx context.Context, in <-chan contract.Frame) ([]byte, error) {
	var pcm []byte
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case f, ok := <-in:
			if !ok {
				if len(pcm) == 0 {
					return nil, fmt.Errorf("%w: dashscope: no audio", contract.ErrBadInput)
				}
				return pcm, nil
			}
			data, isAudio, err := audioFrame(f)
			if err != nil {
				return nil, err
			}
			if isAudio {
				if len(pcm)+len(data) > asrMaxAudio {
					return nil, fmt.Errorf("%w: dashscope: audio longer than %d MiB", contract.ErrBadInput, asrMaxAudio>>20)
				}
				pcm = append(pcm, data...)
			}
		}
	}
}

// wavFile 给单声道 PCM16 加 44 字节的 WAV 头。
func wavFile(pcm []byte, rate int) []byte {
	b := make([]byte, 44, 44+len(pcm))
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+len(pcm)))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1) // PCM
	binary.LittleEndian.PutUint16(b[22:], 1) // 单声道
	binary.LittleEndian.PutUint32(b[24:], uint32(rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(len(pcm)))
	return append(b, pcm...)
}

func dataURL(wav []byte) string {
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wav)
}

func asrOptions(p asrParams) map[string]any {
	o := map[string]any{}
	if p.Language != "" {
		o["language"] = p.Language
	}
	if p.EnableITN != nil {
		o["enable_itn"] = *p.EnableITN
	}
	return o
}

// ---------- HTTP 公共 ----------

// postJSON 带鉴权 POST，非 2xx 归类成上游错误，返回响应体。
func (m *asrModel) postJSON(ctx context.Context, path string, body any, headers map[string]string) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.Endpoint+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return m.do(req, true)
}

func (m *asrModel) getJSON(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.Endpoint+path, nil)
	if err != nil {
		return nil, err
	}
	return m.do(req, true)
}

// do 发请求；auth 为 false 时不带密钥（OSS 上传和带签名的结果地址：带了反而泄露密钥给存储服务）。
func (m *asrModel) do(req *http.Request, auth bool) ([]byte, error) {
	if auth {
		req.Header.Set("Authorization", "Bearer "+m.key)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dashscope: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, asrResultLimit))
	if err != nil {
		return nil, fmt.Errorf("dashscope: read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		if len(body) > 2048 {
			body = body[:2048]
		}
		return nil, fmt.Errorf("dashscope: %w", httpError(resp.StatusCode, body))
	}
	return body, nil
}

// bodyError 处理「HTTP 200 里装着错误」：有错误码就归类返回。
func bodyError(body []byte) error {
	var b struct {
		Code any `json:"code"`
	}
	if json.Unmarshal(body, &b) == nil && b.Code != nil && b.Code != "" {
		if code, msg, ok := errorBody(body); ok {
			return fmt.Errorf("dashscope: %w", classify(0, code, msg))
		}
	}
	return nil
}

// ---------- openai：兼容接口整段识别 ----------

func (m *asrModel) compatible(ctx context.Context, c contract.Call, wav []byte, p asrParams) (string, error) {
	body := map[string]any{
		"model": m.cfg.Model,
		"messages": []any{map[string]any{
			"role":    contract.RoleUser,
			"content": []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": dataURL(wav)}}},
		}},
		"stream": false,
	}
	if o := asrOptions(p); len(o) > 0 {
		body["asr_options"] = o // 文档的 cURL 样例放在顶层（Python SDK 用 extra_body 传，落到线上也是顶层）
	}
	raw, err := m.postJSON(ctx, "/compatible-mode/v1/chat/completions", body, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *usage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("dashscope: decode: %w", err)
	}
	if len(resp.Choices) == 0 {
		if err := bodyError(raw); err != nil {
			return "", err
		}
		return "", errors.New("dashscope: no choices in recognition response")
	}
	resp.Usage.report(c)
	return strings.TrimSpace(resp.Choices[0].Message.Content), nil
}

// ---------- dashscope：原生同步接口整段识别 ----------

// multimodalBody 按模型系列拼请求体。qwen3-asr 系和 qwen-audio-3.x 系的形状不同（见文件头）。
func (m *asrModel) multimodalBody(wav []byte, p asrParams) map[string]any {
	var content []any
	params := map[string]any{}
	if strings.HasPrefix(strings.ToLower(m.cfg.Model), "qwen3-asr") {
		content = []any{map[string]any{"audio": dataURL(wav)}}
		if o := asrOptions(p); len(o) > 0 {
			params["asr_options"] = o
		}
	} else {
		content = []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": dataURL(wav)}}}
		// SDK 样例和 HTTP API 文档里 sample_rate 都是字符串（真测 3.1 接受）
		params["format"], params["sample_rate"] = "wav", strconv.Itoa(asrRate)
		if p.Language != "" {
			params["language_hints"] = []string{p.Language} // 文档：最多 4 个，我们只给一个
		}
		if len(p.Vocabulary) > 0 {
			params["vocabulary"] = vocabMap(p.Vocabulary)
		}
		if p.Diarize {
			params["speaker_diarization_enabled"] = true // 文档：只有 qwen-audio-3.1-asr-flash 支持
		}
	}
	return map[string]any{
		"model":      m.cfg.Model,
		"input":      map[string]any{"messages": []any{map[string]any{"role": contract.RoleUser, "content": content}}},
		"parameters": params,
	}
}

// nativeUsage 是原生接口的 usage：按 token 计（qwen3-asr 同步）或按秒计（filetrans、实时）。
type nativeUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	InputTokensDetails *struct {
		AudioTokens int64 `json:"audio_tokens"`
	} `json:"input_tokens_details"`
	Seconds  float64 `json:"seconds"`
	Duration float64 `json:"duration"` // run-task 识别事件里的时长（秒）
}

func (u *nativeUsage) report(c contract.Call) {
	if u == nil {
		return
	}
	cu := contract.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, InputAudioSeconds: u.Seconds}
	if cu.InputAudioSeconds == 0 {
		cu.InputAudioSeconds = u.Duration
	}
	if d := u.InputTokensDetails; d != nil {
		cu.InputAudioTokens = d.AudioTokens
	}
	if cu != (contract.Usage{}) {
		c.Report(cu)
	}
}

func (m *asrModel) multimodal(ctx context.Context, c contract.Call, wav []byte, p asrParams) (string, error) {
	raw, err := m.postJSON(ctx, "/api/v1/services/aigc/multimodal-generation/generation", m.multimodalBody(wav, p),
		map[string]string{"X-DashScope-SSE": "disable"})
	if err != nil {
		return "", err
	}
	if err := bodyError(raw); err != nil {
		return "", err
	}
	var resp struct {
		Output struct {
			Text    *string `json:"text"` // qwen-audio-3.x（SDK 样例、HTTP API 文档读 output.text；真测 3.1 如此）
			Choices []struct {
				Message struct {
					Content json.RawMessage `json:"content"` // qwen3-asr：[{"text":…}]
				} `json:"message"`
			} `json:"choices"`
			// Sentences：qwen-audio-3.1 开了说话人分离时才有，每句带 speaker_id（HTTP API 文档）
			Sentences []struct {
				ID        *int64 `json:"sentence_id"`
				Text      string `json:"text"`
				SpeakerID *int64 `json:"speaker_id"`
			} `json:"sentences"`
		} `json:"output"`
		Usage *nativeUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("dashscope: decode: %w", err)
	}
	resp.Usage.report(c)
	if p.Diarize {
		if len(resp.Output.Sentences) == 0 && resp.Output.Text != nil && strings.TrimSpace(*resp.Output.Text) != "" {
			return "", errors.New("dashscope: diarize was on but the response has no sentences")
		}
		// 每句一条定稿字幕带说话人（contract.Transcribe：diarize 的结果），全文照旧由 Run 发
		for i, s := range resp.Output.Sentences {
			id := "s" + strconv.Itoa(i+1)
			if s.ID != nil {
				id = "s" + strconv.FormatInt(*s.ID, 10)
			}
			cp := contract.Caption{Role: contract.CaptionSource, ID: id, Text: s.Text, Final: true}
			if s.SpeakerID != nil {
				cp.Speaker = strconv.FormatInt(*s.SpeakerID, 10)
			}
			b, _ := json.Marshal(cp)
			if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
				return "", err
			}
		}
	}
	if len(resp.Output.Choices) > 0 {
		if t, ok := contentText(resp.Output.Choices[0].Message.Content); ok {
			return t, nil
		}
	}
	if resp.Output.Text != nil {
		return strings.TrimSpace(*resp.Output.Text), nil
	}
	return "", errors.New("dashscope: no text in recognition response")
}

// contentText 取 message.content：字符串，或 [{"text":…}] 片段数组拼起来。
func contentText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), true
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return strings.TrimSpace(b.String()), true
}

// ---------- filetrans：上传到 OSS 后异步转写 ----------

func (m *asrModel) filetrans(ctx context.Context, c contract.Call, wav []byte, p asrParams) (string, error) {
	ref, err := m.upload(ctx, wav)
	if err != nil {
		return "", err
	}
	input := map[string]any{"file_urls": []string{ref}} // qwen-audio-3.x filetrans：SDK asr.jobs.create
	if strings.HasPrefix(strings.ToLower(m.cfg.Model), "qwen3-asr") {
		input = map[string]any{"file_url": ref} // qwen3-asr-flash-filetrans：文档 REST 样例用单数
	}
	params := asrOptions(p) // 文档：parameters 里放 language、enable_itn
	body := map[string]any{"model": m.cfg.Model, "input": input, "parameters": params}
	raw, err := m.postJSON(ctx, "/api/v1/services/audio/asr/transcription", body, map[string]string{
		"X-DashScope-Async": "enable",
		// oss:// 引用要服务端解析成可读地址，SDK 带上传的请求都加这个头（resources/_oss.py OSS_RESOLVE_HEADERS）
		"X-DashScope-OssResourceResolve": "enable",
	})
	if err != nil {
		return "", err
	}
	var created struct {
		Output struct {
			TaskID string `json:"task_id"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.Output.TaskID == "" {
		if err := bodyError(raw); err != nil {
			return "", err
		}
		return "", fmt.Errorf("dashscope: no task_id in transcription response")
	}
	resultURL, err := m.poll(ctx, c, created.Output.TaskID)
	if err != nil {
		return "", err
	}
	return m.fetchTranscript(ctx, resultURL)
}

// upload 取上传凭证，把 WAV 用 PostObject 表单传到 OSS，返回 oss://{upload_dir}/{文件名}。
// 表单字段和顺序照 SDK upload_local_file；file 必须是最后一个字段（OSS PostObject 的要求）。
func (m *asrModel) upload(ctx context.Context, wav []byte) (string, error) {
	raw, err := m.getJSON(ctx, "/api/v1/uploads?action=getPolicy&model="+url.QueryEscape(m.cfg.Model))
	if err != nil {
		return "", err
	}
	var pol struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &pol); err != nil || pol.Data == nil {
		return "", fmt.Errorf("dashscope: upload policy response has no data")
	}
	field := func(k string) (string, error) {
		s, _ := pol.Data[k].(string)
		if s == "" {
			return "", fmt.Errorf("dashscope: upload policy is missing %s", k)
		}
		return s, nil
	}
	var vals [7]string
	for i, k := range []string{"upload_host", "upload_dir", "oss_access_key_id", "signature", "policy", "x_oss_object_acl", "x_oss_forbid_overwrite"} {
		if vals[i], err = field(k); err != nil {
			return "", err
		}
	}
	host, dir := vals[0], vals[1]
	u, err := url.Parse(host)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
		return "", fmt.Errorf("dashscope: upload policy has a bad upload_host")
	}
	name := "vox-" + randHex(8) + ".wav"
	key := dir + "/" + name

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, kv := range [][2]string{
		{"OSSAccessKeyId", vals[2]}, {"Signature", vals[3]}, {"policy", vals[4]}, {"key", key},
		{"x-oss-object-acl", vals[5]}, {"x-oss-forbid-overwrite", vals[6]},
		{"success_action_status", "200"}, {"x-oss-content-type", "audio/wav"},
	} {
		if err := w.WriteField(kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
	h.Set("Content-Type", "audio/wav")
	fw, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	fw.Write(wav)
	w.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if _, err := m.do(req, false); err != nil {
		return "", fmt.Errorf("upload audio: %w", err)
	}
	return "oss://" + key, nil
}

// poll 轮询任务到 SUCCEEDED，返回结果地址。间隔 0.5 s 起、×1.5、封顶 2 s；总时长交给 ctx。
func (m *asrModel) poll(ctx context.Context, c contract.Call, id string) (string, error) {
	wait := asrPollStart
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", ctx.Err()
		case <-t.C:
		}
		raw, err := m.getJSON(ctx, "/api/v1/tasks/"+url.PathEscape(id))
		if err != nil {
			return "", err
		}
		var task struct {
			Output struct {
				Status  string `json:"task_status"`
				Code    string `json:"code"`
				Message string `json:"message"`
				Result  *struct {
					URL string `json:"transcription_url"`
				} `json:"result"` // qwen3-asr-flash-filetrans（文档）
				Results []struct {
					URL     string `json:"transcription_url"`
					Status  string `json:"subtask_status"`
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"results"` // qwen-audio-3.x filetrans（SDK examples/…/asr_file.py）
			} `json:"output"`
			Usage *nativeUsage `json:"usage"`
		}
		if err := json.Unmarshal(raw, &task); err != nil {
			return "", fmt.Errorf("dashscope: decode task: %w", err)
		}
		o := task.Output
		switch o.Status {
		case "PENDING", "RUNNING":
			wait = min(time.Duration(float64(wait)*1.5), asrPollMax)
			continue
		case "SUCCEEDED":
		default:
			return "", fmt.Errorf("dashscope: transcription task %s: %w", strings.ToLower(nonEmpty(o.Status, "unknown")), classify(0, o.Code, o.Message))
		}
		task.Usage.report(c)
		if o.Result != nil && o.Result.URL != "" {
			return o.Result.URL, nil
		}
		if len(o.Results) > 0 {
			r := o.Results[0]
			if r.Status != "" && r.Status != "SUCCEEDED" {
				return "", fmt.Errorf("dashscope: transcription failed: %w", classify(0, r.Code, r.Message))
			}
			if r.URL != "" {
				return r.URL, nil
			}
		}
		return "", errors.New("dashscope: transcription succeeded without a transcription_url")
	}
}

// fetchTranscript 下载结果 JSON（地址自带签名，不带密钥），各声道的 text 按 channel 顺序换行拼起来。
func (m *asrModel) fetchTranscript(ctx context.Context, rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("dashscope: bad transcription_url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	raw, err := m.do(req, false)
	if err != nil {
		return "", fmt.Errorf("fetch transcript: %w", err)
	}
	var res struct {
		Transcripts []struct {
			Text string `json:"text"`
		} `json:"transcripts"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("dashscope: decode transcript: %w", err)
	}
	texts := make([]string, 0, len(res.Transcripts))
	for _, t := range res.Transcripts {
		texts = append(texts, strings.TrimSpace(t.Text))
	}
	return strings.Join(texts, "\n"), nil
}

// ---------- 流式公共 ----------

// asrSink 把识别结果交给调用方：Duplex 发字幕快照，Unary 攒定稿句子最后一次性给全文。
type asrSink struct {
	call   contract.Call
	finals []string
	last   map[string]string // 句子 ID → 最近发过的快照，相同就不重发
}

func (s *asrSink) caption(ctx context.Context, id, text string, final bool) error {
	if final {
		s.finals = append(s.finals, text)
	}
	if s.call.Mode != contract.Duplex {
		return nil
	}
	if s.last == nil {
		s.last = map[string]string{}
	}
	if !final && s.last[id] == text {
		return nil
	}
	s.last[id] = text
	if final {
		delete(s.last, id)
	}
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionSource, ID: id, Text: text, Final: final})
	return s.call.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
}

// done 在上游正常结束时调用：Unary 交出全文和 turn_end；Duplex 每句已经随字幕发了。
func (s *asrSink) done(ctx context.Context) error {
	if s.call.Mode == contract.Duplex {
		return nil
	}
	if err := s.call.Out.Put(ctx, contract.Text(strings.Join(s.finals, ""))); err != nil {
		return err
	}
	return s.call.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

// pumpAudio 把输入音频交给 send，输入关闭时调 finish。Duplex 的 CtlInterrupt 对识别没有意义，跳过。
func pumpAudio(ctx context.Context, in <-chan contract.Frame, send func([]byte) error, finish func() error) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-in:
			if !ok {
				return finish()
			}
			data, isAudio, err := audioFrame(f)
			if err != nil {
				return err
			}
			if isAudio && len(data) > 0 {
				if err := send(data); err != nil {
					return err
				}
			}
		}
	}
}

func (m *asrModel) dial(ctx context.Context, wsURL string) (*websocket.Conn, error) {
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + m.key}},
	})
	if err != nil {
		return nil, dialError(err, resp)
	}
	conn.SetReadLimit(asrReadLimit)
	return conn, nil
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}

// ---------- ws：run-task / finish-task ----------

func (m *asrModel) runTaskFrame(task, action string, p asrParams) map[string]any {
	header := map[string]any{"action": action, "task_id": task, "streaming": "duplex"}
	if action == "finish-task" {
		return map[string]any{"header": header, "payload": map[string]any{"input": map[string]any{}}}
	}
	params := map[string]any{"format": "pcm", "sample_rate": asrRate}
	if p.Language != "" {
		params["language_hints"] = []string{p.Language} // dictate 清单；SDK 的 parameters 原样透传；Qwen-Audio-ASR-Streaming 文档同名
	}
	if len(p.Vocabulary) > 0 {
		params["vocabulary"] = vocabMap(p.Vocabulary) // Qwen-Audio-ASR-Streaming 客户端事件文档（未真测）；只有声明了热词的模型走到这里
	}
	return map[string]any{"header": header, "payload": map[string]any{
		"task_group": "audio", "task": "asr", "function": "recognition",
		"model": m.cfg.Model, "parameters": params, "input": map[string]any{},
	}}
}

type taskEvent struct {
	Header struct {
		Event        string `json:"event"`
		ErrorCode    string `json:"error_code"`
		ErrorMessage string `json:"error_message"`
	} `json:"header"`
	Payload struct {
		Output struct {
			Sentence *struct {
				ID          *int64 `json:"sentence_id"`
				BeginTime   *int64 `json:"begin_time"`
				Text        string `json:"text"`
				SentenceEnd *bool  `json:"sentence_end"`
			} `json:"sentence"`
		} `json:"output"`
		Usage *nativeUsage `json:"usage"`
	} `json:"payload"`
}

func (m *asrModel) runTask(ctx context.Context, c contract.Call, p asrParams) error {
	conn, err := m.dial(ctx, wsx.HTTPToWS(m.cfg.Endpoint)+"/api-ws/v1/inference")
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	msgs := wsx.Pump(ctx, conn)
	task := randHex(16)
	if err := writeJSON(ctx, conn, m.runTaskFrame(task, "run-task", p)); err != nil {
		return fmt.Errorf("dashscope: send run-task: %w", err)
	}
	// 收到 task-started 才能发音频（SDK run_task / 文档交互流程）
	for started := false; !started; {
		ev, err := readTaskEvent(ctx, msgs)
		if err != nil {
			return err
		}
		switch ev.Header.Event {
		case "task-started":
			started = true
		case "task-failed", "task-finished":
			return taskError(ev)
		}
	}
	if c.Mode == contract.Duplex {
		if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
			return err
		}
	}
	go func() {
		err := pumpAudio(ctx, c.In,
			func(b []byte) error { return conn.Write(ctx, websocket.MessageBinary, b) },
			func() error { return writeJSON(ctx, conn, m.runTaskFrame(task, "finish-task", p)) })
		if err != nil {
			cancel(err)
		}
	}()
	sink := &asrSink{call: c}
	var use *nativeUsage
	n := 0
	for {
		ev, err := readTaskEvent(ctx, msgs)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		if ev.Payload.Usage != nil {
			use = ev.Payload.Usage // SDK Recognition 每个事件覆盖一次 usage，取最后一份
		}
		switch ev.Header.Event {
		case "result-generated":
			s := ev.Payload.Output.Sentence
			if s == nil {
				continue
			}
			id := "s" + strconv.Itoa(n)
			if s.ID != nil {
				id = "s" + strconv.FormatInt(*s.ID, 10)
			} else if s.BeginTime != nil {
				id = "t" + strconv.FormatInt(*s.BeginTime, 10)
			}
			final := s.SentenceEnd == nil || *s.SentenceEnd
			if final {
				n++
			}
			if err := sink.caption(ctx, id, s.Text, final); err != nil {
				return err
			}
		case "task-finished":
			use.report(c)
			return sink.done(ctx)
		case "task-failed":
			use.report(c)
			return taskError(ev)
		}
	}
}

func readTaskEvent(ctx context.Context, msgs <-chan wsx.Msg) (taskEvent, error) {
	for {
		select {
		case <-ctx.Done():
			return taskEvent{}, ctx.Err()
		case msg, ok := <-msgs:
			if !ok {
				return taskEvent{}, errors.New("dashscope: connection closed before task-finished")
			}
			if msg.Err != nil {
				return taskEvent{}, fmt.Errorf("dashscope: read: %w", msg.Err)
			}
			var ev taskEvent
			if json.Unmarshal(msg.Data, &ev) != nil {
				continue // 二进制或非 JSON（识别不回音频），跳过
			}
			return ev, nil
		}
	}
}

func taskError(ev taskEvent) error {
	if ev.Header.Event == "task-finished" {
		return errors.New("dashscope: task finished before it started")
	}
	return fmt.Errorf("dashscope: %w", classify(0, ev.Header.ErrorCode, ev.Header.ErrorMessage))
}

// ---------- realtime：qwen3-asr-flash-realtime ----------

func (m *asrModel) realtimeSession(p asrParams) map[string]any {
	s := map[string]any{"input_audio_format": "pcm", "sample_rate": asrRate}
	// turn_detection 不写 = 服务端 VAD 断句（文档默认）；Vox 的实时模型都自己断句
	if p.Language != "" {
		s["input_audio_transcription"] = map[string]any{"language": p.Language}
	}
	return s
}

type rtASREvent struct {
	Type   string `json:"type"`
	ItemID string `json:"item_id"`
	Text   string `json:"text"`
	Stash  string `json:"stash"`
	Trans  string `json:"transcript"`
	Error  *struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (m *asrModel) runRealtime(ctx context.Context, c contract.Call, p asrParams) error {
	conn, err := m.dial(ctx, wsx.HTTPToWS(m.cfg.Endpoint)+"/api-ws/v1/realtime?model="+url.QueryEscape(m.cfg.Model))
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	msgs := wsx.Pump(ctx, conn)
	seq := 0
	event := func(v map[string]any) error {
		seq++
		v["event_id"] = "event_" + strconv.Itoa(seq) // 文档：event_id 必填
		return writeJSON(ctx, conn, v)
	}
	// session.created → session.update → session.updated（和 livetranslate 同一套握手）
	for step := 0; step < 2; {
		ev, err := readRTEvent(ctx, msgs)
		if err != nil {
			return err
		}
		switch ev.Type {
		case "session.created":
			if err := event(map[string]any{"type": "session.update", "session": m.realtimeSession(p)}); err != nil {
				return fmt.Errorf("dashscope: send session.update: %w", err)
			}
			step = 1
		case "session.updated":
			if step == 1 {
				step = 2
			}
		case "error":
			return rtASRError(ev)
		}
	}
	if c.Mode == contract.Duplex {
		if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
			return err
		}
	}
	go func() {
		err := pumpAudio(ctx, c.In,
			func(b []byte) error {
				return event(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(b)})
			},
			func() error { return event(map[string]any{"type": "session.finish"}) })
		if err != nil {
			cancel(err)
		}
	}()
	sink := &asrSink{call: c}
	for {
		ev, err := readRTEvent(ctx, msgs)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		switch ev.Type {
		case "conversation.item.input_audio_transcription.text":
			// text 是已确认的前缀，stash 是还可能改的尾巴；两者拼起来是这句话当前的完整快照（文档）
			if err := sink.caption(ctx, ev.ItemID, ev.Text+ev.Stash, false); err != nil {
				return err
			}
		case "conversation.item.input_audio_transcription.completed":
			if err := sink.caption(ctx, ev.ItemID, ev.Trans, true); err != nil {
				return err
			}
		case "conversation.item.input_audio_transcription.failed":
			// 一句识别失败、会话还在：Duplex 报这一轮出错；Unary 只有一次机会，直接失败
			ue := rtASRError(ev)
			if c.Mode != contract.Duplex {
				return ue
			}
			var e *contract.UpstreamError
			te := contract.TurnEnd{Reason: contract.TurnError, Message: ue.Error()}
			if errors.As(ue, &e) {
				te.Code, te.Message = e.Code, e.Message
			}
			if err := c.Out.Put(ctx, te.Frame()); err != nil {
				return err
			}
		case "session.finished":
			return sink.done(ctx)
		case "error":
			return rtASRError(ev)
		}
	}
}

func readRTEvent(ctx context.Context, msgs <-chan wsx.Msg) (rtASREvent, error) {
	for {
		select {
		case <-ctx.Done():
			return rtASREvent{}, ctx.Err()
		case msg, ok := <-msgs:
			if !ok {
				return rtASREvent{}, errors.New("dashscope: connection closed before session.finished")
			}
			if msg.Err != nil {
				return rtASREvent{}, fmt.Errorf("dashscope: read: %w", msg.Err)
			}
			var ev rtASREvent
			if json.Unmarshal(msg.Data, &ev) != nil {
				continue
			}
			return ev, nil
		}
	}
}

func rtASRError(ev rtASREvent) error {
	var code, msg string
	if ev.Error != nil {
		code, msg = nonEmpty(ev.Error.Code, ev.Error.Type), ev.Error.Message
	}
	return fmt.Errorf("dashscope: %w", classify(0, code, msg))
}

// ---------- 小工具 ----------

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
