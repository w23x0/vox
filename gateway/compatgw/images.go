package compatgw

// POST /v1/images/generations：OpenAI 生图，形状对照 openai-python 3.66 的 types/image_generate_params.py、
// images_response.py。文字提示交给生图模型（约定见 contract/ability.go），一张图一个 data[].b64_json。
//
// 认领的字段：model（profile 名）、prompt、n → n、size → size（"宽x高"；auto = 不传）、output_format → format、
// quality / background / moderation（auto = 不传，其余原样）、output_compression、style（原样）——
// 这些交给 driver，模型不支持时由 driver 报 400。response_format 只能 b64_json（Vox 不托管图片，没有 url）；
// stream 只能 false，partial_images 只能 0。丢掉 user、safety_identifier。其余字段一律 400。
// 另收 ?params=（同 /v1/audio/*），放厂商特有参数（如 negative_prompt、seed）。
//
// 响应：created、data（每张图 b64_json；模型在图片帧之前发了改写后的提示词时带 revised_prompt）、
// output_format（所有图编码一致时）、usage（driver 报了 token 时，按 OpenAI 的 input_tokens_details 拆图片 / 文字）。

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

func (s *server) imagesGenerations(w http.ResponseWriter, r *http.Request) {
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
	model, prompt, err := parseImageRequest(body, params)
	if err != nil {
		badRequestOpenAI(w, "", "%s", strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return
	}
	spec, ok := findProfile(t, model)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("%v: %q", engine.ErrUnknownProfile, model))
		return
	}
	switch {
	case spec == nil || !slices.Contains(spec.Output, contract.KindImage):
		badRequestOpenAI(w, "unsupported_model", "model %q does not declare image output (not an image generation model)", model)
		return
	case !slices.Contains(spec.Modes, contract.Unary):
		badRequestOpenAI(w, "unsupported_model", "model %q does not support unary calls", model)
		return
	}
	frames, usage, err := runOnce(r.Context(), t, engine.OpenOptions{Profile: model, Mode: contract.Unary, Params: rawParams(params), Timeout: callTimeout},
		[]contract.Frame{contract.Text(prompt)})
	if err != nil {
		failEngine(chatDialect, w, err)
		return
	}
	data := []map[string]any{}
	var revised string
	var codecs []string
	for _, f := range frames {
		switch {
		case isTextDelta(f):
			revised += string(f.Data)
		case f.Kind == contract.KindImage:
			item := map[string]any{"b64_json": base64.StdEncoding.EncodeToString(f.Data)}
			if revised != "" {
				item["revised_prompt"] = revised
				revised = ""
			}
			data = append(data, item)
			if !slices.Contains(codecs, f.Codec) {
				codecs = append(codecs, f.Codec)
			}
		}
	}
	if len(data) == 0 {
		writeOpenAIError(w, http.StatusBadGateway, "", fmt.Sprintf("model %q returned no image", model))
		return
	}
	resp := map[string]any{"created": time.Now().Unix(), "data": data}
	if len(codecs) == 1 && oneOf(codecs[0], contract.CodecPNG, contract.CodecJPEG, contract.CodecWebP) {
		resp["output_format"] = codecs[0]
	}
	if u := usage; u != nil && (u.InputTokens > 0 || u.OutputTokens > 0) {
		resp["usage"] = map[string]any{
			"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "total_tokens": u.InputTokens + u.OutputTokens,
			"input_tokens_details": map[string]any{"image_tokens": u.InputImageTokens, "text_tokens": u.InputTokens - u.InputImageTokens},
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseImageRequest 解析请求体，把映射出来的 driver 参数放进 params。
func parseImageRequest(body []byte, params map[string]any) (model, prompt string, err error) {
	f, err := decodeFields(body)
	if err != nil {
		return "", "", err
	}
	var size, format, respFormat string
	var n *int
	var stream bool
	var partial int
	_, e1 := f.take("model", &model)
	_, e2 := f.take("prompt", &prompt)
	_, e3 := f.take("n", &n)
	_, e4 := f.take("size", &size)
	_, e5 := f.take("output_format", &format)
	_, e6 := f.take("response_format", &respFormat)
	_, e7 := f.take("stream", &stream)
	_, e8 := f.take("partial_images", &partial)
	// 原样交给 driver 的：取「等于没开」的值（auto）时不传
	passed := map[string]any{}
	var e9 error
	for _, k := range []string{"quality", "background", "moderation", "style", "output_compression"} {
		var v any
		ok, err := f.take(k, &v)
		if err != nil && e9 == nil {
			e9 = err
		}
		if ok && v != "auto" {
			passed[k] = v
		}
	}
	f.drop("user", "safety_identifier")
	if err := firstErr(e1, e2, e3, e4, e5, e6, e7, e8, e9, f.rest()); err != nil {
		return "", "", err
	}
	switch {
	case model == "":
		return "", "", badRequest("model is required")
	case strings.TrimSpace(prompt) == "":
		return "", "", badRequest("prompt is required")
	case respFormat == "url":
		return "", "", badRequest("response_format url is not supported: Vox does not host images; use b64_json")
	case respFormat != "" && respFormat != "b64_json":
		return "", "", badRequest("response_format %q is not supported; use b64_json", respFormat)
	case stream:
		return "", "", badRequest("stream is not supported: images come back in one response")
	case partial != 0:
		return "", "", badRequest("partial_images needs streaming, which is not supported")
	case n != nil && *n < 1:
		return "", "", badRequest("n must be at least 1")
	}
	if n != nil {
		passed["n"] = *n
	}
	if size != "" && size != "auto" {
		if !validSize(size) {
			return "", "", badRequest("size must be WIDTHxHEIGHT like 1024x1024 (or auto), got %q", size)
		}
		passed["size"] = size
	}
	if format != "" {
		passed["format"] = format
	}
	for k, v := range passed {
		if err := setParam(params, k, v, k); err != nil {
			return "", "", badRequest("%v", err)
		}
	}
	return model, prompt, nil
}

func validSize(s string) bool {
	a, b, ok := strings.Cut(s, "x")
	return ok && isDigits(a) && isDigits(b)
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
