package gemini

// 整段转写（gemini-transcribe-1 等）：Interactions API，一次 HTTP 请求。**仅对照文档，未真测**（没有 Google 密钥）。
//
// 出处（2026-12-11 取）：
//   - 指南 https://ai.google.dev/gemini-api/docs/transcribe.md.txt：
//     POST {endpoint}/v1beta/interactions（x-goog-api-key 头），body {"model", "input": [{"type":"audio", …}],
//     "generation_config": {"transcription_config": {"language_codes", "custom_vocabulary", "mode"}}}；
//     分说话人 = mode {"type":"verbatim","diarization_mode":"speaker"}（最多 8 人，音频不超过 15 分钟）；
//     全文在 steps[].content[] 的 text 里（SDK 叫 output_text），verbatim 时 annotations 里有 word_info：
//     不要时间戳时每条 word_info 是一段（text + speaker / language_code，没有时间）。
//     音频可以内联 base64（file-input-methods.md.txt：内联整个请求最大 100 MB）。
//   - 参考 https://ai.google.dev/api/interactions-api.md.txt：AudioContent {type, data, mime_type}，
//     TranscriptionConfig（「If present, ASR is enabled」），Interaction.status
//     （completed / incomplete / failed / cancelled / in_progress / requires_action / requires_continuation），
//     Usage {total_input_tokens, total_output_tokens, total_thought_tokens, total_cached_tokens, input_tokens_by_modality}。
//   - 数据存留 https://ai.google.dev/gemini-api/docs/interactions.md.txt：缺省 store=true（服务端保存交互记录，
//     免费层 1 天、付费层 55 天）；我们只做一次性转写，发 store=false，不让录音转写留在服务端。
//
// 映射：16 kHz PCM16 攒齐 → WAV → input[0] {"type":"audio","data":base64,"mime_type":"audio/wav"}；
// source_language → language_codes；vocabulary → custom_vocabulary（最多 1000）；diarize → mode verbatim + diarization_mode speaker。
// 输出：Unary 一个纯文本帧（全文）+ turn_end；diarize 时先按 word_info 每段发一条定稿原文字幕，Speaker 照原样（文档样例写 spk:0，
// 参考里的字段说明写 spk_1，两处不一致，原样转交不改写）。status = incomplete 时 turn_end 报 length。
//
// 没把握的地方：
//   - Google 的 Cloud 文档（docs.cloud.google.com/gemini/platform/models/gemini/transcribe-1）说同步转写也能走
//     GenerateContent；ai.google.dev 的指南只给了 Interactions API 的写法，这里只按后者实现。
//   - 不开时间戳的 verbatim 是否每条 word_info 都是一整段：指南原话如此，没有样例。
//   - 长音频（文档建议 1–8 小时用 background=true 再轮询）：没实现，长度只受内联上限约束，请求时间交给 ctx。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/w23x0/Vox/contract"
)

const (
	// batchMaxPCM：攒音频的上限。内联请求最大 100 MB，base64 放大 4/3，留出余量取 64 MiB（16 kHz 单声道约 35 分钟）。
	batchMaxPCM  = 64 << 20
	batchMaxResp = 16 << 20
)

type batchModel struct {
	cfg  config
	key  string
	http *http.Client
}

func newBatchModel(c config, key string) *batchModel {
	return &batchModel{cfg: c, key: key, http: &http.Client{}} // 不设 Timeout，生命周期交给 ctx
}

func (m *batchModel) Spec() contract.Spec {
	return contract.Spec{
		Modes:       []contract.Mode{contract.Unary},
		Description: contract.DescribeKnown(knownModels, m.cfg.Model),
		Input:       []contract.Kind{contract.KindAudio},
		Output:      []contract.Kind{contract.KindText},
		Transcribe:  transcribeAbility(m.cfg.Model),
		AudioIn:     &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: inRate, Channels: 1},
		Upstream:    m.cfg.upstream(),
	}
}

type batchParams struct {
	Source     string   `json:"source_language"`
	Vocabulary []string `json:"vocabulary"`
	Diarize    bool     `json:"diarize"`
}

func (m *batchModel) Run(ctx context.Context, c contract.Call) error {
	if c.Mode != contract.Unary {
		return contract.ErrUnsupported
	}
	var p batchParams
	if len(c.Params) > 0 {
		dec := json.NewDecoder(bytes.NewReader(c.Params))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return fmt.Errorf("%w: gemini: bad params (known: source_language, vocabulary, diarize): %v", contract.ErrBadInput, err)
		}
	}
	if err := checkTranscribe(m.cfg.Model, transcribeAbility(m.cfg.Model), p.Vocabulary, p.Diarize); err != nil {
		return err
	}
	pcm, err := collectPCM(ctx, c.In)
	if err != nil {
		return err
	}
	raw, err := m.post(ctx, m.body(pcm, p))
	if err != nil {
		return err
	}
	res, err := parseInteraction(raw)
	if err != nil {
		return err
	}
	if res.usage != (contract.Usage{}) {
		c.Report(res.usage)
	}
	if p.Diarize {
		for i, seg := range res.segments {
			b, _ := json.Marshal(contract.Caption{Role: contract.CaptionSource, ID: "seg-" + strconv.Itoa(i), Text: seg.Text, Final: true, Speaker: seg.Speaker})
			if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
				return err
			}
		}
	}
	if err := c.Out.Put(ctx, contract.Text(res.text)); err != nil {
		return err
	}
	reason := contract.TurnStop
	if res.status == "incomplete" {
		reason = contract.TurnLength
	}
	return c.Out.Put(ctx, contract.EndTurn(reason))
}

// body 拼 interactions.create 的请求体（指南 REST 例子）。
func (m *batchModel) body(pcm []byte, p batchParams) map[string]any {
	tc := map[string]any{}
	if lc := languageCodes(p.Source); lc != nil {
		tc["language_codes"] = lc
	}
	if len(p.Vocabulary) > 0 {
		tc["custom_vocabulary"] = p.Vocabulary
	}
	if p.Diarize {
		tc["mode"] = map[string]any{"type": "verbatim", "diarization_mode": "speaker"}
	}
	return map[string]any{
		"model":             m.cfg.Model,
		"input":             []any{map[string]any{"type": "audio", "data": base64.StdEncoding.EncodeToString(wavFile(pcm, inRate)), "mime_type": "audio/wav"}},
		"generation_config": map[string]any{"transcription_config": tc},
		"store":             false,
	}
}

func (m *batchModel) post(ctx context.Context, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.Endpoint+"/"+m.cfg.APIVersion+"/interactions", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", m.key)
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, batchMaxResp))
	if err != nil {
		return nil, fmt.Errorf("gemini: read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("gemini: interactions: %w", bodyError(resp.StatusCode, raw))
	}
	return raw, nil
}

type segment struct {
	Text    string
	Speaker string
}

type interactionResult struct {
	status   string
	text     string
	segments []segment
	usage    contract.Usage
}

// parseInteraction 读 Interaction：model_output 步骤里的文本拼成全文，word_info 收成分段。
func parseInteraction(raw []byte) (interactionResult, error) {
	var it struct {
		Status string `json:"status"`
		Steps  []struct {
			Type    string `json:"type"`
			Content []struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Annotations []struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					Speaker string `json:"speaker"`
				} `json:"annotations"`
			} `json:"content"`
		} `json:"steps"`
		Usage *struct {
			TotalInputTokens   int64 `json:"total_input_tokens"`
			TotalOutputTokens  int64 `json:"total_output_tokens"`
			TotalThoughtTokens int64 `json:"total_thought_tokens"`
			TotalCachedTokens  int64 `json:"total_cached_tokens"`
			InputByModality    []struct {
				Modality string `json:"modality"`
				Tokens   int64  `json:"tokens"`
			} `json:"input_tokens_by_modality"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &it); err != nil {
		return interactionResult{}, fmt.Errorf("gemini: decode interaction: %w", err)
	}
	var res interactionResult
	if u := it.Usage; u != nil {
		res.usage = contract.Usage{
			InputTokens: u.TotalInputTokens, OutputTokens: u.TotalOutputTokens + u.TotalThoughtTokens,
			ReasoningTokens: u.TotalThoughtTokens, CacheReadTokens: u.TotalCachedTokens,
		}
		for _, d := range u.InputByModality {
			if d.Modality == "audio" {
				res.usage.InputAudioTokens += d.Tokens
			}
		}
	}
	switch it.Status {
	case "completed", "incomplete":
	case "":
		if _, _, _, _, ok := errorBody(raw); ok {
			return res, fmt.Errorf("gemini: interactions: %w", bodyError(0, raw))
		}
		return res, errors.New("gemini: interaction response has no status")
	default:
		// failed / cancelled / in_progress（我们没开 background，不该出现）/ requires_* 都当这次失败
		return res, fmt.Errorf("gemini: interaction %s", it.Status)
	}
	var sb strings.Builder
	for _, st := range it.Steps {
		if st.Type != "model_output" {
			continue
		}
		for _, ct := range st.Content {
			if ct.Type != "text" {
				continue
			}
			sb.WriteString(ct.Text)
			for _, a := range ct.Annotations {
				if a.Type == "word_info" {
					res.segments = append(res.segments, segment{Text: a.Text, Speaker: a.Speaker})
				}
			}
		}
	}
	res.status, res.text = it.Status, strings.TrimSpace(sb.String())
	return res, nil
}

// collectPCM 攒齐输入的 16 kHz PCM16。控制帧跳过；文本、图片、别的编码报错（转写模型只听声音）。
func collectPCM(ctx context.Context, in <-chan contract.Frame) ([]byte, error) {
	var pcm []byte
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case f, ok := <-in:
			if !ok {
				if len(pcm) == 0 {
					return nil, fmt.Errorf("%w: gemini: no audio", contract.ErrBadInput)
				}
				return pcm, nil
			}
			switch {
			case f.Kind == contract.KindControl:
			case f.Kind == contract.KindAudio && f.Codec == contract.CodecPCM16:
				if len(pcm)+len(f.Data) > batchMaxPCM {
					return nil, fmt.Errorf("%w: gemini: audio longer than %d MiB (inline request limit)", contract.ErrBadInput, batchMaxPCM>>20)
				}
				pcm = append(pcm, f.Data...)
			case f.Kind == contract.KindAudio:
				return nil, fmt.Errorf("%w: gemini: wants %s audio, got %q", contract.ErrBadInput, contract.CodecPCM16, f.Codec)
			default:
				return nil, fmt.Errorf("%w: gemini: transcription models take audio only, got a %s frame", contract.ErrBadInput, f.Kind)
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
