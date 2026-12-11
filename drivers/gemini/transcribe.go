package gemini

// 实时转写（Live API 上的 gemini-transcribe-live-1 等）。**仅对照文档，未真测**（没有 Google 密钥）。
//
// 出处（2026-12-11 取）：
//   - 模型页 https://ai.google.dev/gemini-api/docs/models/gemini-transcribe-live-1.md.txt：
//     模型名 gemini-transcribe-live-1，输入 16-bit PCM（8 kHz 或 16 kHz），输出流式文本（临时 + 定稿），
//     单次会话最长 10 分钟，自定义词最多 1000 个，不支持分说话人和词级时间戳。
//   - 指南 https://ai.google.dev/gemini-api/docs/live-api/live-transcribe.md.txt：
//     setup = {model, generationConfig.responseModalities ["TEXT"], inputAudioTranscription {languageCodes, customVocabulary, mode}}；
//     音频 realtimeInput.audio（audio/pcm;rate=16000，建议 100 ms 一块），结束发 realtimeInput.audioStreamEnd（Hybrid VAD：立刻定稿）；
//     服务端 serverContent.interimInputTranscription（说话时的临时识别）、serverContent.inputTranscription（停顿 / 一段结束时的定稿）。
//   - 字段表 https://ai.google.dev/api/live.md.txt（AudioTranscriptionConfig、BidiGenerateContentServerContent）。
//
// 映射：
//
//	source_language  inputAudioTranscription.languageCodes = [代码]（BCP-47，只是识别提示）；空或 auto = 自动识别
//	vocabulary       inputAudioTranscription.customVocabulary（最多 1000 个）
//	diarize          报错：模型页写明实时转写不支持分说话人（要用整段的 gemini-transcribe-1）
//	modality         只收空或 text（转写只出文字）；target_language、voice、instructions、文本 / 系统消息一律报错
//
// 输出：每段一个字幕 ID（src-N）。临时识别发 final=false 的快照，定稿发 final=true 的快照，然后换下一个 ID。
// 不发 smart 模式（mode 不传 = VERBATIM），所以定稿是这一段的文字，不是整场会话累计（SMART 才是累计）。
//
// 没把握的地方：
//   - interimInputTranscription.text 是「这一段到目前为止的整句」还是增量：文档的例子用 \r 覆盖同一行打印，
//     字段说明写「Low latency transcription updated while the user is speaking」，按整句快照处理。真测时核对。
//   - 收到定稿前会不会有多条 interim 属于不同段、定稿会不会拆成多条：文档没写，按「一段若干 interim + 一条定稿」处理。
//   - responseModalities 是 TEXT，模型会不会另外发 modelTurn 文本：文档没说会；万一发了，不当识别结果（丢掉），免得重复。
//   - 会话 10 分钟上限、goAway / sessionResumption：没实现续接，断了报错结束，由调用方重连（和对话模型一样）。
//   - 8 kHz 电话音频：Spec 只声明 16 kHz，网关负责重采样，不用 8 kHz。

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/w23x0/Vox/contract"
)

// transcribeVocab：两个 Transcribe 1 模型一次最多 1000 个自定义词（模型页、指南）。
const transcribeVocab = 1000

// transcribeLangs 是模型页「Supported languages」表里的 BCP-47 代码（两个 Transcribe 1 模型的表相同）。
// 表前写的是「88 / 93 种语言，包括下面这些」，表里只列了 83 个：表不全，代码又只是识别提示，所以同时声明 AnyLanguage。
var transcribeLangs = []string{
	"af-ZA", "ja-JP", "am-ET", "jv-ID", "ar-EG", "kea-CV", "hy-AM", "kn-IN", "as-IN", "kk-KZ", "az-AZ", "ko-KR",
	"be-BY", "ky-KG", "bn-BD", "lv-LV", "bn-IN", "ln-CD", "bs-BA", "lt-LT", "bg-BG", "mk-MK", "rup-BG", "ms-MY",
	"my-MM", "ml-IN", "yue-Hant-HK", "mt-MT", "ca-ES", "cmn-Hans-CN", "ceb", "mr-IN", "km-KH", "mn-MN", "hr-HR",
	"ne-NP", "cs-CZ", "nb-NO", "da-DK", "or-IN", "nl-NL", "pl-PL", "en-GB", "pt-BR", "en-IN", "pt-PT", "en-US",
	"pa-IN", "et-EE", "pa-Guru-IN", "fa-IR", "ro-RO", "fil-PH", "ru-RU", "fi-FI", "sr-RS", "fr-FR", "sd-Arab-IN",
	"gl-ES", "sk-SK", "ka-GE", "sl-SI", "de-DE", "es-419", "el-GR", "es-US", "gu-IN", "sw-KE", "ha-NG", "sv-SE",
	"he-IL", "tg-TJ", "hi-IN", "te-IN", "hu-HU", "th-TH", "is-IS", "tr-TR", "id-ID", "uk-UA", "it-IT", "uz-UZ", "vi-VN",
}

// transcribeAbility 是转写模型声明的能力。只有 Transcribe 1 这一代（模型名以 -1 结尾）照文档写满；
// 别的转写模型（gemini-3.5-transcribe 等，文档只说「同一套请求」）只声明能识别、语种当提示、不给就自动。
func transcribeAbility(model string) *contract.Transcribe {
	t := &contract.Transcribe{AnyLanguage: true, AutoLanguage: true}
	switch model {
	case "gemini-transcribe-live-1":
		t.Languages, t.Vocabulary = transcribeLangs, transcribeVocab
	case "gemini-transcribe-1":
		t.Languages, t.Vocabulary, t.Diarize = transcribeLangs, transcribeVocab, true
	}
	return t
}

// checkTranscribe 按声明的能力检查 vocabulary / diarize（两种转写模型共用）。
func checkTranscribe(model string, ab *contract.Transcribe, vocab []string, diarize bool) error {
	switch {
	case diarize && !ab.Diarize:
		return fmt.Errorf("%w: gemini: %s cannot tell speakers apart (diarize); use gemini-transcribe-1 on recorded audio", contract.ErrBadInput, model)
	case len(vocab) > 0 && ab.Vocabulary == 0:
		return fmt.Errorf("%w: gemini: %s: custom vocabulary is not documented for this model", contract.ErrBadInput, model)
	case len(vocab) > ab.Vocabulary:
		return fmt.Errorf("%w: gemini: vocabulary has %d terms, %s takes at most %d", contract.ErrBadInput, len(vocab), model, ab.Vocabulary)
	}
	for _, w := range vocab {
		if strings.TrimSpace(w) == "" {
			return fmt.Errorf("%w: gemini: empty vocabulary term", contract.ErrBadInput)
		}
	}
	return nil
}

// languageCodes 把 source_language 换成 languageCodes / language_codes 的值；nil = 自动识别（两种接口都是不传或空数组）。
func languageCodes(source string) []string {
	if source == "" || source == "auto" {
		return nil
	}
	return []string{source}
}

// transcribeSetup 是转写模型的 setup（指南 Get started / Custom vocabulary 的 WebSockets 例子）。
func (m *liveModel) transcribeSetup(p liveParams, instructions string) (map[string]any, error) {
	switch {
	case p.Target != "" || p.Echo != nil:
		return nil, fmt.Errorf("%w: gemini: %s 是转写模型，不收 target_language / echo_target_language", contract.ErrBadInput, m.cfg.Model)
	case p.Voice != "":
		return nil, fmt.Errorf("%w: gemini: %s 只出文字，不收 voice", contract.ErrBadInput, m.cfg.Model)
	case instructions != "" || p.Instructions != "":
		return nil, fmt.Errorf("%w: gemini: %s 是转写模型，不收系统提示（instructions / system 消息）", contract.ErrBadInput, m.cfg.Model)
	case p.Modality != "" && !strings.EqualFold(p.Modality, "text"):
		return nil, fmt.Errorf("%w: gemini: %s 只出文字，modality 只能是 text，收到 %q", contract.ErrBadInput, m.cfg.Model, p.Modality)
	}
	if err := checkTranscribe(m.cfg.Model, transcribeAbility(m.cfg.Model), p.Vocabulary, p.Diarize); err != nil {
		return nil, err
	}
	inT := map[string]any{}
	if lc := languageCodes(p.Source); lc != nil {
		inT["languageCodes"] = lc
	}
	if len(p.Vocabulary) > 0 {
		inT["customVocabulary"] = p.Vocabulary
	}
	return map[string]any{"setup": map[string]any{
		"model":                   "models/" + m.cfg.Model,
		"generationConfig":        map[string]any{"responseModalities": []string{"TEXT"}},
		"inputAudioTranscription": inT,
	}}, nil
}

// txCaption 是转写模型当前这一段字幕。
type txCaption struct {
	n    int    // 已经定稿的段数，当前段的 ID 是 src-n
	text string // 当前段最近一次发出的临时识别；空 = 这一段还没开始
	open bool
}

func (t *txCaption) id() string { return "src-" + strconv.Itoa(t.n) }

// interim 更新当前段的临时识别；和上一次一样就不重发。
func (t *txCaption) interim(text string) []contract.Caption {
	if text == "" || t.open && text == t.text {
		return nil
	}
	t.text, t.open = text, true
	return []contract.Caption{{Role: contract.CaptionSource, ID: t.id(), Text: text}}
}

// final 定稿当前段并换下一个 ID。定稿是空的、之前也没有临时识别（比如只有噪声）时什么都不发。
func (t *txCaption) final(text string) []contract.Caption {
	if text == "" && !t.open {
		return nil
	}
	c := contract.Caption{Role: contract.CaptionSource, ID: t.id(), Text: text, Final: true}
	t.n, t.text, t.open = t.n+1, "", false
	return []contract.Caption{c}
}

// close 在会话结束时把还没定稿的段按最后的临时识别定稿。
func (t *txCaption) close() []contract.Caption {
	if !t.open {
		return nil
	}
	return t.final(t.text)
}

// handleTranscribe 处理转写模型的一条 serverContent。临时识别和定稿可以在同一条消息里，先临时后定稿。
func (r *receiver) handleTranscribe(ctx context.Context, interim, final *transcription, turnComplete bool) (turnDone, captioned bool, err error) {
	var caps []contract.Caption
	if interim != nil {
		caps = append(caps, r.tx.interim(interim.Text)...)
	}
	if final != nil {
		caps = append(caps, r.tx.final(final.Text)...)
	}
	return turnComplete, len(caps) > 0, r.emit(ctx, caps)
}
