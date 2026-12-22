package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/transcribe"
)

// 按模型名直接调用识别模型：model.open 开一次，model.send 送录音，model.end 说完了，
// 宿主用 model 消息推回字幕，最后来一条 modelEnd。

const recognizeTimeout = 2 * time.Minute

// availableModel 是 model.list 里的一项。
type availableModel struct {
	Model       string         `json:"model"`
	Title       string         `json:"title"`
	Spec        *contract.Spec `json:"spec"`
	Unavailable string         `json:"unavailable"`
}

type selectedModel struct {
	name     string
	rate     int
	realtime bool
}

// pickModel 在录音前确认选的模型能用，并取它要的采样率。
func pickModel(set settings, models []availableModel) (selectedModel, error) {
	i := slices.IndexFunc(models, func(m availableModel) bool { return m.Model == set.Model })
	if i < 0 {
		return selectedModel{}, fmt.Errorf("还没有配置识别模型 %s，请在 Vox 里添加", set.Model)
	}
	m := models[i]
	if m.Unavailable != "" {
		return selectedModel{}, fmt.Errorf("识别模型 %s 现在用不了：%s", m.Model, m.Unavailable)
	}
	s := m.Spec
	if s == nil || s.Transcribe == nil || !slices.Contains(s.Modes, contract.Unary) || s.AudioIn == nil ||
		s.AudioIn.Codec != contract.CodecPCM16 || s.AudioIn.Channels != 1 || s.AudioIn.Rate <= 0 {
		return selectedModel{}, fmt.Errorf("模型 %s 不能识别录音", m.Model)
	}
	if !s.Transcribe.CanLanguage(set.Language) {
		return selectedModel{}, fmt.Errorf("识别模型 %s 不支持所选的语种 %q，请换一个语种或模型", m.Model, set.Language)
	}
	return selectedModel{name: m.Model, rate: s.AudioIn.Rate, realtime: transcribe.CanStream(s)}, nil
}

// modelError 是模型调用的失败，code 是服务商报错的分类。
type modelError struct{ msg, code string }

func (e *modelError) Error() string { return e.msg }

// retryPointless 报告换成整段识别再试一次也没用：密钥、权限、参数、额度的问题，或者模型明确拒绝了这句话。
func retryPointless(err error) bool {
	var me *modelError
	if errors.As(err, &me) && slices.Contains([]string{"auth", "permission", "not_found", "bad_request", "rate_limit", "content_filter"}, me.code) {
		return true
	}
	return errors.Is(err, transcribe.ErrTurn)
}

// recognition 是一次进行中的识别。
type recognition struct {
	c       *hostClient
	id      string
	partial func(string)
	col     *transcribe.Collector // 只在读消息的协程里用，done 关闭后才能在别处读
	err     error
	done    chan struct{}
}

func (c *hostClient) recognize(id string, m selectedModel, mode contract.Mode, language string, partial func(string)) (*recognition, error) {
	r := &recognition{c: c, id: id, partial: partial, col: transcribe.NewCollector(mode), done: make(chan struct{})}
	params := map[string]string{}
	if language != "" && language != "auto" {
		params["source_language"] = language
	}
	c.mu.Lock()
	c.running[id] = r
	c.mu.Unlock()
	if err := c.callID("model.open", id, map[string]any{"model": m.name, "mode": mode, "params": params}, nil); err != nil {
		c.mu.Lock()
		delete(c.running, id)
		c.mu.Unlock()
		return nil, err
	}
	return r, nil
}

// send 送一段录音，每帧 frame 字节。等宿主收下才送下一帧，不会积压。
func (r *recognition) send(pcm []byte, frame int) error {
	for chunk := range slices.Chunk(pcm, frame) {
		f := gateway.JSONFrame{Kind: "audio", Codec: contract.CodecPCM16, Data: chunk}
		if err := r.c.callID("model.send", r.id, f, nil); err != nil {
			return err
		}
	}
	return nil
}

// text 说完了，等全文。调用已经提前结束时报它结束的原因。
func (r *recognition) text() (string, error) {
	_ = r.c.callID("model.end", r.id, nil, nil)
	timer := time.NewTimer(recognizeTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
		r.cancel()
		return "", errors.New("等了 2 分钟没有结果，请检查网络，或换一个模型")
	}
	text, err := r.col.Text()
	switch {
	case errors.Is(err, transcribe.ErrTurn):
		return "", fmt.Errorf("服务商没有识别这句话：%w", err)
	case r.err != nil:
		return "", r.err
	case errors.Is(err, transcribe.ErrUnfinished):
		return "", errors.New("服务商结束了会话，还有文字没有定稿")
	}
	return text, err
}

func (r *recognition) cancel() { r.c.cancelModel(r.id) }

func (c *hostClient) cancelModel(id string) { _ = c.callID("model.cancel", id, nil, nil) }

// handleModel 收下宿主推来的模型输出和结束通知。
func (c *hostClient) handleModel(m plugin.Message) {
	c.mu.Lock()
	r := c.running[m.ID]
	if m.Op == "modelEnd" {
		delete(c.running, m.ID)
	}
	c.mu.Unlock()
	if r == nil {
		return
	}
	if m.Op == "modelEnd" {
		if m.Error != "" {
			r.err = &modelError{m.Error, m.Code}
		}
		close(r.done)
		return
	}
	var j gateway.JSONFrame
	if json.Unmarshal(m.Value, &j) != nil {
		return
	}
	f, err := j.Frame()
	if err != nil {
		return
	}
	if p, changed := r.col.Add(f); changed && r.partial != nil {
		r.partial(p.Text)
	}
}

// recognizeWhole 整段识别。
func (a *app) recognizeWhole(job transcribeJob, pcm []byte) (string, error) {
	r, err := a.client.recognize(a.newModelID(), job.model, contract.Unary, job.set.Language, nil)
	if err != nil {
		return "", err
	}
	a.trackModel(r.id, true)
	defer a.trackModel(r.id, false)
	if err := r.send(pcm, job.rate*2); err != nil {
		// 中途送不进去多半是调用已经结束，结束的原因更有用。
		if _, why := r.text(); why != nil {
			err = why
		}
		return "", err
	}
	return r.text()
}

func (a *app) newModelID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextModel++
	return fmt.Sprintf("asr-%d", a.nextModel)
}

// trackModel 记下进行中的调用，取消录音时一起取消。
func (a *app) trackModel(id string, on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if on {
		a.modelIDs[id] = true
	} else {
		delete(a.modelIDs, id)
	}
}

func decodeAudio(raw json.RawMessage) []byte {
	var b64 string
	if json.Unmarshal(raw, &b64) != nil {
		return nil
	}
	pcm, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil
	}
	return pcm
}
