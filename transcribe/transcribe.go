// Package transcribe 给客户端用：把一整段录音交给识别模型，拿回全文（语音输入）。
//
//	res, err := transcribe.WAV(ctx, tenant, "dashscope/qwen-audio-3.1-asr-flash", wav, transcribe.Options{Language: "zh"})
//	fmt.Println(res.Text)
//
// 它只是一次 Unary 识别会话的包装：照样走 engine 的会话、钩子和用量统计，模型由租户里的 profile 决定
// （渠道配置见 channel 包）。只收客户端语音输入用得到的东西：
//
//   - 录音：WAV，16 位 PCM、单声道，采样率等于模型声明的输入采样率（Spec.AudioIn，百炼识别模型是 16 kHz）。
//     别的格式直接报错，不在这里转码、重采样。
//   - Options.Language：语种提示，空 = 自动识别。模型声明不支持的语种直接报错。
//
// 边说边出字（声明了 Duplex 识别的模型）用同一个包里的 Stream，见 stream.go。
//
// 热词、说话人分离、文本规范化这些 driver 支持的参数这里不开放；客户端真用到了再加。
//
// 验证：只用本地假的百炼服务测过（transcribe_test.go）。真调用 qwen-audio-3.1-asr-flash 的入口是
// TestLiveWAV（VOX_LIVE_DASHSCOPE=1 才跑），这个接口本身**还没有真测过**。
package transcribe

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// Options 是一次识别的参数。
type Options struct {
	// Language 是语种代码（如 zh、en），空或 "auto" = 自动识别。
	Language string
}

// Result 是识别结果。
type Result struct {
	Text string // 全文；录音里没人说话时可以是空串
	// Usage 是这次调用的用量；UsageReported 为 false 表示 driver 没报（和「用了 0」区分开）。
	Usage         contract.Usage
	UsageReported bool
}

// ErrFormat：录音格式不对（不是 WAV、不是 16 位 PCM 单声道、采样率不对）。它也是 contract.ErrBadInput。
var ErrFormat = fmt.Errorf("%w: transcribe: unsupported recording", contract.ErrBadInput)

// maxFrames 是一段录音最多切成几帧送进会话。会话的音频输入队列满了会丢旧帧（给实时语音用的），
// 整段录音一帧都不能丢：切成的帧数少于队列容量（engine 里是 50），一次全放进去也不会满。
// 送完再用 Session.InputDropped 核对一遍。
const maxFrames = 32

// ErrTurn 表示模型明确报告某句失败。调用方不应自动重发录音。
var ErrTurn = errors.New("transcribe: model rejected a turn")

func turnFailure(f contract.Frame) error {
	te, _ := contract.ParseTurnEnd(f)
	if te.Reason == contract.TurnError || te.Reason == contract.TurnContentFilter {
		return fmt.Errorf("%w: %s %s %s", ErrTurn, te.Reason, te.Code, te.Message)
	}
	return nil
}

func canTranscribe(spec *contract.Spec, mode contract.Mode) bool {
	return spec != nil && spec.Transcribe != nil && slices.Contains(spec.Modes, mode) &&
		spec.AudioIn != nil && spec.AudioIn.Codec == contract.CodecPCM16 && spec.AudioIn.Channels == 1 &&
		spec.AudioIn.Rate > 0 && (mode != contract.Duplex || spec.AudioIn.Rate >= 10)
}

// openRecognition 只选一次模型。路线摘要可能来自另一个候选，
// 因此在 Start 之前按实际选中的模型核对语种和音频格式。
func openRecognition(ctx context.Context, t *engine.Tenant, profile string, mode contract.Mode, language string) (*engine.Session, int, error) {
	lang := strings.TrimSpace(language)
	if lang == "auto" {
		lang = ""
	}
	var params json.RawMessage
	if lang != "" {
		params, _ = json.Marshal(map[string]string{"source_language": lang})
	}
	sess, err := t.Open(ctx, engine.OpenOptions{Profile: profile, Mode: mode, Params: params, Caller: "transcribe"})
	if err != nil {
		return nil, 0, fmt.Errorf("transcribe: %w", err)
	}
	spec, ok := sess.Spec()
	if !ok || !canTranscribe(&spec, mode) {
		sess.Cancel()
		return nil, 0, fmt.Errorf("%w: transcribe: selected model for %q cannot transcribe mono pcm16 in %s mode", contract.ErrBadInput, profile, mode)
	}
	if !spec.Transcribe.CanLanguage(lang) {
		sess.Cancel()
		if lang == "" {
			return nil, 0, fmt.Errorf("%w: transcribe: profile %q cannot detect the language; set Language", contract.ErrBadInput, profile)
		}
		return nil, 0, fmt.Errorf("%w: transcribe: profile %q does not take language %q", contract.ErrBadInput, profile, lang)
	}
	return sess, spec.AudioIn.Rate, nil
}

// WAV 识别一段 WAV 录音，返回全文。ctx 取消时会话随之取消、上游连接关闭，返回 ctx 的错误。
func WAV(ctx context.Context, t *engine.Tenant, profile string, wav []byte, o Options) (Result, error) {
	sess, rate, err := openRecognition(ctx, t, profile, contract.Unary, o.Language)
	if err != nil {
		return Result{}, err
	}
	defer sess.Cancel()
	pcm, err := PCMFromWAV(wav, rate)
	if err != nil {
		return Result{}, err
	}
	if len(pcm) == 0 {
		return Result{}, fmt.Errorf("%w: transcribe: recording has no audio", contract.ErrBadInput)
	}
	sub := sess.Subscribe(queue.Reliable, 64, contract.KindText, contract.KindControl)
	sess.Start()

	chunk := max(rate/10*2, (len(pcm)+maxFrames-1)/maxFrames) // 至少 100 ms 一帧，最多 maxFrames 帧
	chunk += chunk % 2                                        // 不切开一个采样
	var sendErr, dropErr error
	for off, n := 0, 0; off < len(pcm); off, n = off+chunk, n+1 {
		f := contract.Frame{Kind: contract.KindAudio, Seq: uint64(n + 1), TS: int64(off/2) * 1_000_000 / int64(rate),
			Codec: contract.CodecPCM16, Data: pcm[off:min(off+chunk, len(pcm))]}
		if sendErr = sess.Send(sess.Context(), f); sendErr != nil {
			break
		}
	}
	if sendErr == nil && sess.InputDropped() > 0 {
		dropErr = errors.New("transcribe: audio frames were dropped before the model read them")
	}
	if sendErr == nil && dropErr == nil {
		sess.CloseInput()
	} else {
		sess.Cancel()
	}

	// 读到会话输出关闭为止。纯文本帧是全文（可能分几帧，按顺序拼）；只发定稿字幕不发纯文本的 driver 用字幕拼。
	// 两种都发的（开了 diarize 的百炼：每句一条字幕 + 一个全文）只取纯文本，免得同一段话拼两遍。
	var text, captions strings.Builder
	var turnErr error
	for f := range sub.C() {
		switch {
		case f.Kind == contract.KindText && f.Codec == contract.CodecText:
			text.Write(f.Data)
		case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
			var c contract.Caption
			if json.Unmarshal(f.Data, &c) == nil && c.Role == contract.CaptionSource && c.Final {
				captions.WriteString(c.Text)
			}
		case f.IsControl(contract.CtlTurnEnd):
			if turnErr == nil {
				turnErr = turnFailure(f)
			}
		}
	}
	<-sess.Done()

	switch {
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case dropErr != nil:
		return Result{}, dropErr
	case sess.Err() != nil:
		return Result{}, fmt.Errorf("transcribe: %w", sess.Err())
	case sendErr != nil:
		return Result{}, sendErr
	case turnErr != nil:
		return Result{}, turnErr
	case errors.Is(sub.Err(), hub.ErrSlowConsumer):
		return Result{}, errors.New("transcribe: model output overflowed")
	}
	res := Result{Text: text.String()}
	if res.Text == "" {
		res.Text = captions.String()
	}
	res.Usage, res.UsageReported = sess.Usage()
	return res, nil
}

// PCMFromWAV 从 WAV 里取出 16 位 PCM 单声道的采样数据，并检查采样率等于 rate。
// 只认标准 PCM（格式码 1）；跳过 fmt / data 以外的块（LIST 等）。别的都报 ErrFormat。
func PCMFromWAV(wav []byte, rate int) ([]byte, error) {
	if len(wav) < 12 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, fmt.Errorf("%w: not a WAV file", ErrFormat)
	}
	var haveFmt bool
	for b := wav[12:]; len(b) >= 8; {
		id, size := string(b[0:4]), binary.LittleEndian.Uint32(b[4:8])
		b = b[8:]
		if uint64(size) > uint64(len(b)) {
			return nil, fmt.Errorf("%w: WAV chunk %q is truncated (%d bytes declared, %d left)", ErrFormat, id, size, len(b))
		}
		body := b[:size]
		switch id {
		case "fmt ":
			if size < 16 {
				return nil, fmt.Errorf("%w: WAV fmt chunk too short", ErrFormat)
			}
			format, channels := binary.LittleEndian.Uint16(body[0:]), binary.LittleEndian.Uint16(body[2:])
			r, bits := binary.LittleEndian.Uint32(body[4:]), binary.LittleEndian.Uint16(body[14:])
			switch {
			case format != 1:
				return nil, fmt.Errorf("%w: WAV format %d, want plain PCM (1)", ErrFormat, format)
			case channels != 1:
				return nil, fmt.Errorf("%w: WAV has %d channels, want mono", ErrFormat, channels)
			case bits != 16:
				return nil, fmt.Errorf("%w: WAV has %d-bit samples, want 16-bit", ErrFormat, bits)
			case int(r) != rate:
				return nil, fmt.Errorf("%w: WAV is %d Hz, the model wants %d Hz", ErrFormat, r, rate)
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, fmt.Errorf("%w: WAV data chunk before fmt chunk", ErrFormat)
			}
			if size%2 != 0 {
				return nil, fmt.Errorf("%w: WAV data has an odd number of bytes", ErrFormat)
			}
			return body, nil
		}
		b = b[size:]
		if size%2 == 1 && len(b) > 0 { // RIFF 块按偶数对齐
			b = b[1:]
		}
	}
	return nil, fmt.Errorf("%w: WAV has no data chunk", ErrFormat)
}
