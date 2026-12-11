package compatgw

// OpenAI 音频接口，形状对照 openai-python 3.66 的 types/audio 和 resources/audio：
//
//	POST /v1/audio/transcriptions  上传一段录音（multipart），交给能做 Unary 的识别模型，回全文
//	POST /v1/audio/speech          一段文字交给合成语音模型（约定见 contract/ability.go），回音频字节
//
// 两个接口都另收 ?params=<URL 编码的 JSON 对象>：直接交给 driver 的参数（和 /v1/realtime 一样），
// 放 OpenAI 格式里没有的统一参数或厂商参数（如 diarize、TTS 的 language）。和表单 / 请求体映射出来的参数重名时报 400。
// 用量照常经 engine 的计费钩子记账；转写的 JSON 响应另带 OpenAI 格式的 usage。
//
// # /v1/audio/transcriptions
//
// 表单字段：model（profile 名）、file（必须是 WAV：整数 PCM 8/16/24/32 位或浮点，多声道平均成单声道，
// 重采样到模型的 AudioIn；Vox 没有纯 Go 的 mp3 / ogg / flac / m4a 解码，这些格式回 400 并提示先转成 WAV）、
// language → source_language（模型声明了语种表时按表检查）、keywords[] → vocabulary（按模型声明的上限检查）、
// response_format（json 默认 / text）、stream（只能 false）。
// 回 400：prompt（Vox 的识别模型没有对应的统一参数）、verbose_json / srt / vtt / diarized_json（要时间戳或分段，
// Unary 识别只给全文）、temperature、include、timestamp_granularities、chunking_strategy、languages、
// known_speaker_*，以及其他没认领的字段。
// profile 必须能做 Unary 识别；只能 Duplex 的识别模型请用 /v1/realtime?intent=transcription。
//
// # /v1/audio/speech
//
// JSON 字段：model、input（文字）、voice（字符串或 {"id": …}）→ voice、instructions → instructions、
// speed → speed（1 = 不传）、response_format（必填：wav / pcm）、stream_format（只能 audio）。
// instructions / speed 交给 driver，模型不支持时由 driver 报 400。
// response_format 必填：OpenAI 不填时是 mp3，Vox 没有 mp3 编码器，不能悄悄换成别的格式。
// wav 用模型输出的采样率；pcm 和 OpenAI 一样是 24 kHz 16 位单声道小端裸数据（按需重采样）。
// mp3 / opus / aac / flac 回 400（media/ 里没有这些编码器）。模型输出必须是 pcm16 单声道。
// profile 必须声明 AudioOut、能做 Unary 或 ServerStream；整段合成完才回响应（不边合成边发）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/media/resample"
	"github.com/w23x0/Vox/media/wav"
)

// maxAudioUpload 是上传录音的上限，和 OpenAI 一样 25 MB。
const maxAudioUpload = 25 << 20

// queryParams 解析 ?params=（交给 driver 的参数，JSON 对象）。
func queryParams(r *http.Request) (map[string]any, error) {
	params := map[string]any{}
	if p := r.URL.Query().Get("params"); p != "" {
		if err := json.Unmarshal([]byte(p), &params); err != nil || params == nil {
			return nil, errors.New("params must be a URL-encoded JSON object")
		}
	}
	return params, nil
}

// setParam 把映射出来的参数放进 params；?params= 里已经有同名的就报错，免得两处的值打架时悄悄选一个。
func setParam(params map[string]any, key string, v any, from string) error {
	if _, dup := params[key]; dup {
		return fmt.Errorf("%s sets driver parameter %q, which ?params= also sets; give it once", from, key)
	}
	params[key] = v
	return nil
}

func rawParams(params map[string]any) json.RawMessage {
	if len(params) == 0 {
		return nil
	}
	raw, _ := json.Marshal(params) // 值都来自 JSON / 表单解码
	return raw
}

func badRequestOpenAI(w http.ResponseWriter, code, format string, a ...any) {
	writeOpenAIError(w, http.StatusBadRequest, code, fmt.Sprintf(format, a...))
}

// ---------- /v1/audio/transcriptions ----------

// form 是解析后的 multipart 表单。逐个 take 走，剩下的就是没认领的。
type form struct {
	values map[string][]string
	files  map[string][]*multipart.FileHeader
}

func (f form) take(key string) (string, bool) {
	v, ok := f.values[key]
	delete(f.values, key)
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[len(v)-1], true
}

// list 取走数组字段：SDK 按 key[] 重复发，手写的请求也可能用 key。
func (f form) list(key string) []string {
	out := append(slices.Clone(f.values[key+"[]"]), f.values[key]...)
	delete(f.values, key+"[]")
	delete(f.values, key)
	return out
}

func (f form) rest() error {
	var keys []string
	for k := range f.values {
		keys = append(keys, k)
	}
	for k := range f.files {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	return fmt.Errorf("unsupported parameter(s): %s", strings.Join(keys, ", "))
}

// transcribeInput 检查 profile 能不能经这个接口识别，返回它要的输入格式。
func transcribeInput(spec *contract.Spec, model string) (*contract.AudioFormat, error) {
	if spec != nil && spec.Transcribe == nil {
		return nil, fmt.Errorf("model %q is not a speech recognition model (it declares no transcribe ability)", model)
	}
	if spec != nil && !slices.Contains(spec.Modes, contract.Unary) {
		return nil, fmt.Errorf("model %q only transcribes live audio (duplex); use /v1/realtime?intent=transcription", model)
	}
	in, err := rtAudioFormat(spec, false) // 没声明能力的（echo）按 24 kHz 单声道 PCM16 试
	if err == nil && in == nil {
		err = fmt.Errorf("model %q does not accept audio input", model)
	}
	return in, err
}

func (s *server) audioTranscriptions(w http.ResponseWriter, r *http.Request) {
	t, err := s.resolve(r)
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	params, err := queryParams(r)
	if err != nil {
		badRequestOpenAI(w, "invalid_value", "%v", err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAudioUpload+1<<20)
	if err := r.ParseMultipartForm(maxAudioUpload + 1<<20); err != nil {
		badRequestOpenAI(w, "", "expected a multipart/form-data body with file and model (at most %d MB): %v", maxAudioUpload>>20, err)
		return
	}
	defer r.MultipartForm.RemoveAll()
	req, err := parseTranscription(form{values: r.MultipartForm.Value, files: r.MultipartForm.File})
	if err != nil {
		badRequestOpenAI(w, "", "%v", err)
		return
	}
	model, language, keywords, format := req.model, req.language, req.keywords, req.format

	spec, ok := findProfile(t, model)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("%v: %q", engine.ErrUnknownProfile, model))
		return
	}
	in, err := transcribeInput(spec, model)
	if err != nil {
		badRequestOpenAI(w, "unsupported_model", "%v", err)
		return
	}
	if language != "" {
		if spec != nil && !spec.Transcribe.CanLanguage(language) {
			badRequestOpenAI(w, "unsupported_value", "model %q cannot be told language %q (see transcribe.languages in /v1/models)", model, language)
			return
		}
		err = setParam(params, "source_language", language, "language")
	}
	if len(keywords) > 0 && err == nil {
		switch {
		case spec != nil && spec.Transcribe.Vocabulary == 0:
			err = fmt.Errorf("model %q does not take custom vocabulary (keywords)", model)
		case spec != nil && len(keywords) > spec.Transcribe.Vocabulary:
			err = fmt.Errorf("%d keywords given, model %q takes at most %d", len(keywords), model, spec.Transcribe.Vocabulary)
		default:
			err = setParam(params, "vocabulary", keywords, "keywords")
		}
	}
	if err != nil {
		badRequestOpenAI(w, "unsupported_value", "%v", err)
		return
	}

	pcm, rate, err := readWAV(req.file)
	if err != nil {
		badRequestOpenAI(w, "invalid_value", "file: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	res := transcribeClip(ctx, t, model, rate, in.Rate, txJob{pcm: pcm, params: rawParams(params)})
	if res.err != nil {
		failEngine(chatDialect, w, res.err)
		return
	}
	if format == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, res.text)
		return
	}
	u := res.usage
	if !res.used {
		u = contract.Usage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": res.text, "usage": usageObject(u, res.secs)})
}

type transcriptionRequest struct {
	model, language, format string
	keywords                []string
	file                    *multipart.FileHeader
}

// parseTranscription 认领表单字段，不支持的报错。
func parseTranscription(f form) (transcriptionRequest, error) {
	var req transcriptionRequest
	req.model, _ = f.take("model")
	files := f.files["file"]
	delete(f.files, "file")
	req.language, _ = f.take("language")
	req.keywords = f.list("keywords")
	format, ok := f.take("response_format")
	if !ok {
		format = "json"
	}
	req.format = format
	prompt, _ := f.take("prompt")
	stream, _ := f.take("stream")
	var reject string
	for _, k := range []string{"temperature", "chunking_strategy"} {
		if _, ok := f.take(k); ok && reject == "" {
			reject = k
		}
	}
	for _, k := range []string{"include", "timestamp_granularities", "languages", "known_speaker_names", "known_speaker_references"} {
		if len(f.list(k)) > 0 && reject == "" {
			reject = k
		}
	}
	switch {
	case req.model == "":
		return req, errors.New("model is required")
	case len(files) != 1:
		return req, errors.New("exactly one file is required")
	case format != "json" && format != "text":
		return req, fmt.Errorf("response_format %q is not supported: Vox returns the whole text only, as json or text (no timestamps or segments)", format)
	case prompt != "":
		return req, errors.New("prompt is not supported: Vox recognition models have no prompt parameter; pass names and terms as keywords[] instead")
	case stream != "" && stream != "false":
		return req, errors.New("streaming transcription is not supported here; use /v1/realtime?intent=transcription")
	case reject != "":
		return req, fmt.Errorf("parameter %q is not supported", reject)
	}
	req.file = files[0]
	return req, f.rest()
}

// readWAV 读上传的文件，解成单声道 PCM16，返回字节和采样率。
func readWAV(fh *multipart.FileHeader) ([]byte, int, error) {
	file, err := fh.Open()
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	b, err := io.ReadAll(io.LimitReader(file, maxAudioUpload+1))
	if err != nil {
		return nil, 0, err
	}
	if len(b) > maxAudioUpload {
		return nil, 0, fmt.Errorf("larger than %d MB", maxAudioUpload>>20)
	}
	s, f, err := wav.Decode(b)
	if errors.Is(err, wav.ErrNotWAV) {
		return nil, 0, fmt.Errorf("%q is not a WAV file; Vox only decodes WAV (PCM), convert first, e.g. ffmpeg -i in.mp3 -ac 1 -ar 16000 out.wav", fh.Filename)
	}
	if err != nil {
		return nil, 0, err
	}
	s = wav.Mono(s, f.Channels)
	if len(s) == 0 {
		return nil, 0, errors.New("the audio is empty")
	}
	return pcmBytes(s), f.Rate, nil
}

// ---------- /v1/audio/speech ----------

func (s *server) audioSpeech(w http.ResponseWriter, r *http.Request) {
	t, err := s.resolve(r)
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	params, err := queryParams(r)
	if err != nil {
		badRequestOpenAI(w, "invalid_value", "%v", err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		badRequestOpenAI(w, "", "read body: %v", err)
		return
	}
	req, err := parseSpeech(body, params)
	if err != nil {
		badRequestOpenAI(w, "", "%s", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return
	}
	spec, ok := findProfile(t, req.model)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("%v: %q", engine.ErrUnknownProfile, req.model))
		return
	}
	mode, out, err := speechTarget(spec, req.model)
	if err != nil {
		badRequestOpenAI(w, "unsupported_model", "%v", err)
		return
	}
	frames, _, err := runOnce(r.Context(), t, engine.OpenOptions{Profile: req.model, Mode: mode, Params: rawParams(params), Timeout: callTimeout},
		[]contract.Frame{contract.Text(req.input)})
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	var pcm []byte
	for _, f := range frames {
		if f.Kind != contract.KindAudio {
			continue
		}
		if f.Codec != contract.CodecPCM16 {
			writeOpenAIError(w, http.StatusBadGateway, "", fmt.Sprintf("model %q returned %s audio; only pcm16 can be converted to %s", req.model, f.Codec, req.format))
			return
		}
		pcm = append(pcm, f.Data...)
	}
	if len(pcm) == 0 {
		writeOpenAIError(w, http.StatusBadGateway, "", fmt.Sprintf("model %q returned no audio", req.model))
		return
	}
	switch req.format {
	case "wav":
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav.Encode(pcm, wav.Format{Rate: out.Rate, Channels: 1}))
	case "pcm":
		rs, err := resample.New(out.Rate, rtRate, 1)
		if err != nil {
			writeOpenAIError(w, http.StatusBadGateway, "", fmt.Sprintf("cannot convert the model's %d Hz audio to 24 kHz pcm: %v; use response_format wav", out.Rate, err))
			return
		}
		w.Header().Set("Content-Type", "audio/pcm")
		_, _ = w.Write(pcmBytes(rs.Process(nil, samples(pcm))))
	}
}

type speechRequest struct {
	model, input, format string
}

// parseSpeech 解析请求体，把映射出来的 driver 参数放进 params。
func parseSpeech(body []byte, params map[string]any) (speechRequest, error) {
	f, err := decodeFields(body)
	if err != nil {
		return speechRequest{}, err
	}
	var req speechRequest
	var voice json.RawMessage
	var instructions, streamFormat string
	var speed *float64
	_, e1 := f.take("model", &req.model)
	_, e2 := f.take("input", &req.input)
	_, e3 := f.take("voice", &voice)
	_, e4 := f.take("instructions", &instructions)
	_, e5 := f.take("response_format", &req.format)
	_, e6 := f.take("speed", &speed)
	_, e7 := f.take("stream_format", &streamFormat)
	if err := firstErr(e1, e2, e3, e4, e5, e6, e7, f.rest()); err != nil {
		return req, err
	}
	switch {
	case req.model == "":
		return req, badRequest("model is required")
	case strings.TrimSpace(req.input) == "":
		return req, badRequest("input is required")
	case req.format == "":
		return req, badRequest("response_format is required: Vox returns wav or pcm (OpenAI's default mp3 is not available)")
	case oneOf(req.format, "mp3", "opus", "aac", "flac"):
		return req, badRequest("response_format %q is not supported (Vox has no %s encoder); use wav or pcm", req.format, req.format)
	case req.format != "wav" && req.format != "pcm":
		return req, badRequest("response_format %q is not supported; use wav or pcm", req.format)
	case streamFormat == "sse":
		return req, badRequest("stream_format sse is not supported; the audio comes back as one binary response")
	case streamFormat != "" && streamFormat != "audio":
		return req, badRequest("stream_format %q is not supported", streamFormat)
	}
	if len(voice) > 0 && string(voice) != "null" {
		var name string
		if json.Unmarshal(voice, &name) != nil {
			var obj struct {
				ID string `json:"id"`
			}
			dec := json.NewDecoder(strings.NewReader(string(voice)))
			dec.DisallowUnknownFields()
			if dec.Decode(&obj) != nil || obj.ID == "" {
				return req, badRequest("voice must be a voice name or {\"id\": \"…\"}")
			}
			name = obj.ID
		}
		if name != "" {
			if err := setParam(params, "voice", name, "voice"); err != nil {
				return req, badRequest("%v", err)
			}
		}
	}
	if instructions != "" {
		if err := setParam(params, "instructions", instructions, "instructions"); err != nil {
			return req, badRequest("%v", err)
		}
	}
	if speed != nil && *speed != 1 {
		if err := setParam(params, "speed", *speed, "speed"); err != nil {
			return req, badRequest("%v", err)
		}
	}
	return req, nil
}

// speechTarget 检查 profile 能不能合成语音，返回用哪种调用方式和它的输出格式。
func speechTarget(spec *contract.Spec, model string) (contract.Mode, *contract.AudioFormat, error) {
	if spec == nil || spec.AudioOut == nil {
		return 0, nil, fmt.Errorf("model %q does not declare audio output (not a speech synthesis model)", model)
	}
	var mode contract.Mode
	switch {
	case slices.Contains(spec.Modes, contract.Unary):
		mode = contract.Unary
	case slices.Contains(spec.Modes, contract.ServerStream):
		mode = contract.ServerStream
	default:
		return 0, nil, fmt.Errorf("model %q only does live (duplex) sessions; use /v1/realtime", model)
	}
	out, err := rtAudioFormat(spec, true)
	if err != nil {
		return 0, nil, err
	}
	return mode, out, nil
}
