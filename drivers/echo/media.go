package echo

// 合成语音、生成图片两种假模型，让 /v1/audio/speech、/v1/images/generations 不用密钥也能端到端跑通。
// 调用形状按 contract/ability.go 末尾的约定，不模拟任何厂商：
//
//	{"tts":true}    假装 TTS：Unary / ServerStream，收文字，每个字出 20 ms 的 440 Hz 正弦音（默认 24 kHz 单声道 PCM16，
//	                可用 audio 改采样率）。Unary 出一帧整段，ServerStream 每 100 ms 一帧。
//	                参数只收 voice、language（任意字符串，不影响输出）、format（只能是 pcm16）、sample_rate（按它生成）。
//	{"image":true}  假装生图：Unary，收文字提示，出 n 张纯色图（颜色由提示词算出来，同一提示词同一颜色）。
//	                参数只收 size（"宽x高"，默认 64x64，每边最多 1024）、n（1–4，默认 1）、format（png / jpeg，默认 png）。
//	                不收参考图（KindImage 输入报错）。
//
// 别的参数一律 ErrBadInput：示范「不支持的参数要明确报错」，也让网关的透传有东西可测。

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
	"strings"

	"github.com/w23x0/Vox/contract"
)

const (
	ttsPerRune = 20  // 每个字出多少毫秒的音
	ttsChunk   = 100 // ServerStream 每帧多少毫秒
	imgMaxSide = 1024
	imgMaxN    = 4
)

// strictParams 把调用参数解进 v，有 v 不认识的键就报 ErrBadInput。
func strictParams(raw json.RawMessage, v any, what string) error {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: echo: %s params: %v", contract.ErrBadInput, what, err)
	}
	return nil
}

// collectText 读完输入，把文字拼起来；收到音频、图片帧报 ErrBadInput。
func collectText(ctx context.Context, in <-chan contract.Frame, what string) (string, error) {
	var b strings.Builder
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case f, ok := <-in:
			if !ok {
				return b.String(), nil
			}
			switch {
			case f.Kind == contract.KindControl:
			case f.Kind == contract.KindText:
				b.WriteString(textOf(f))
			default:
				return "", fmt.Errorf("%w: echo: %s takes text only, got %s/%s", contract.ErrBadInput, what, f.Kind, f.Codec)
			}
		}
	}
}

// ---------- 合成语音 ----------

type ttsModel struct {
	model
	spec contract.Spec
}

func (t ttsModel) Spec() contract.Spec { return t.spec }

func (t ttsModel) Run(ctx context.Context, c contract.Call) error {
	if t.usage != nil {
		defer c.Report(*t.usage)
	}
	if c.Mode != contract.Unary && c.Mode != contract.ServerStream {
		return contract.ErrUnsupported
	}
	var p struct {
		Voice      string `json:"voice"`
		Language   string `json:"language"`
		Format     string `json:"format"`
		SampleRate int    `json:"sample_rate"`
	}
	if err := strictParams(c.Params, &p, "tts"); err != nil {
		return err
	}
	if p.Format != "" && p.Format != contract.CodecPCM16 {
		return fmt.Errorf("%w: echo: tts outputs pcm16 only, not %q", contract.ErrBadInput, p.Format)
	}
	rate := t.spec.AudioOut.Rate
	if p.SampleRate != 0 {
		if p.SampleRate < 8000 || p.SampleRate > 48000 {
			return fmt.Errorf("%w: echo: sample_rate must be 8000–48000, got %d", contract.ErrBadInput, p.SampleRate)
		}
		rate = p.SampleRate
	}
	text, err := collectText(ctx, c.In, "tts")
	if err != nil {
		return err
	}
	runes := len([]rune(strings.TrimSpace(text)))
	if runes == 0 {
		return fmt.Errorf("%w: echo: tts needs some text", contract.ErrBadInput)
	}
	pcm := tone(rate, runes*ttsPerRune)
	step := len(pcm)
	if c.Mode == contract.ServerStream {
		step = rate * ttsChunk / 1000 * 2
	}
	for off := 0; off < len(pcm); off += step {
		f := contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm[off:min(off+step, len(pcm))]}
		if err := c.Out.Put(ctx, f); err != nil {
			return err
		}
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

// tone 生成 ms 毫秒的 440 Hz 正弦音（PCM16 小端单声道）。
func tone(rate, ms int) []byte {
	n := rate * ms / 1000
	b := make([]byte, 2*n)
	for i := range n {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

// ---------- 生成图片 ----------

type imageModel struct {
	model
	spec contract.Spec
}

func (m imageModel) Spec() contract.Spec { return m.spec }

func (m imageModel) Run(ctx context.Context, c contract.Call) error {
	if m.usage != nil {
		defer c.Report(*m.usage)
	}
	if c.Mode != contract.Unary {
		return contract.ErrUnsupported
	}
	var p struct {
		Size   string `json:"size"`
		N      *int   `json:"n"`
		Format string `json:"format"`
	}
	if err := strictParams(c.Params, &p, "image"); err != nil {
		return err
	}
	w, h := 64, 64
	if p.Size != "" {
		var err error
		if w, h, err = parseSize(p.Size); err != nil {
			return fmt.Errorf("%w: echo: size: %v", contract.ErrBadInput, err)
		}
		if w > imgMaxSide || h > imgMaxSide {
			return fmt.Errorf("%w: echo: size %s is larger than %dx%d", contract.ErrBadInput, p.Size, imgMaxSide, imgMaxSide)
		}
	}
	n := 1
	if p.N != nil {
		n = *p.N
		if n < 1 || n > imgMaxN {
			return fmt.Errorf("%w: echo: n must be 1–%d, got %d", contract.ErrBadInput, imgMaxN, n)
		}
	}
	codec := contract.CodecPNG
	switch p.Format {
	case "", contract.CodecPNG:
	case contract.CodecJPEG:
		codec = contract.CodecJPEG
	default:
		return fmt.Errorf("%w: echo: image format must be png or jpeg, not %q", contract.ErrBadInput, p.Format)
	}
	prompt, err := collectText(ctx, c.In, "image")
	if err != nil {
		return err
	}
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("%w: echo: image needs a prompt", contract.ErrBadInput)
	}
	hs := fnv.New32a()
	hs.Write([]byte(prompt))
	sum := hs.Sum32()
	for i := range n {
		col := color.RGBA{R: uint8(sum >> 16), G: uint8(sum >> 8), B: uint8(sum) + uint8(i*40), A: 255}
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for j := 0; j < len(img.Pix); j += 4 {
			img.Pix[j], img.Pix[j+1], img.Pix[j+2], img.Pix[j+3] = col.R, col.G, col.B, col.A
		}
		var buf bytes.Buffer
		if codec == contract.CodecJPEG {
			err = jpeg.Encode(&buf, img, nil)
		} else {
			err = png.Encode(&buf, img)
		}
		if err != nil {
			return err
		}
		if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindImage, Codec: codec, Data: buf.Bytes()}); err != nil {
			return err
		}
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}

// parseSize 解析 "宽x高"。
func parseSize(s string) (w, h int, err error) {
	a, b, ok := strings.Cut(s, "x")
	if ok {
		w, err = strconv.Atoi(a)
	}
	if ok && err == nil {
		h, err = strconv.Atoi(b)
	}
	if !ok || err != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("want WIDTHxHEIGHT like 512x512, got %q", s)
	}
	return w, h, nil
}
