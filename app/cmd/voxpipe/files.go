package main

// 文件输入模式：把音频文件按真实时间节奏作为流水线输入，不经过任何音频设备。
// 用来批量录字幕快照（-record），给观看平台提供可重复的回放数据。
//
// 每个 -file 是一路，多路同时开会话、同时起播，模拟程序声音和麦克风两条流水线交叠的真实场景。
// 音频按 20ms 一片、按绝对时刻送出（不累积漂移）——快照到达的时间节奏就是真实使用时的节奏，
// 这是观看平台判断「突发吐字」「改口」等显示行为的依据，所以不能快进喂。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// fileInput 是一个 -file 参数：[路名:]路径。
type fileInput struct {
	stream, path, to string
}

// fileList 实现 flag.Value，让 -file 可以重复给。
type fileList []string

func (l *fileList) String() string     { return strings.Join(*l, ",") }
func (l *fileList) Set(v string) error { *l = append(*l, v); return nil }

func parseInputs(raw []string, to, speakTo string) []fileInput {
	var ins []fileInput
	unnamed := 0
	for _, v := range raw {
		in := fileInput{stream: "listen", path: v}
		if s, p, ok := strings.Cut(v, ":"); ok && s != "" && !strings.ContainsAny(s, `/\.`) {
			in.stream, in.path = s, p
		} else {
			unnamed++
			if unnamed > 1 {
				in.stream = fmt.Sprintf("listen-%d", unnamed)
			}
		}
		in.to = to
		if in.stream == "speak" {
			in.to = speakTo
		}
		ins = append(ins, in)
	}
	return ins
}

// usageHooks 把每个会话的用量和费用累加起来，结束时打印。
type usageHooks struct {
	engine.NopHooks
	mu       sync.Mutex
	usage    contract.Usage
	cost     float64
	currency string
	costErr  error // 有一路算不出费用，总价就不可信
}

func (h *usageHooks) SessionEnd(_ engine.SessionInfo, st engine.Stats, _ error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.usage = h.usage.Add(st.Usage)
	if st.Cost.Err != nil {
		h.costErr = st.Cost.Err
		return
	}
	h.cost += st.Cost.Amount
	h.currency = st.Cost.Currency
}

func (h *usageHooks) summary() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.usage
	s := fmt.Sprintf("用量 input %d（音频 %d）/ output %d（音频 %d）tokens", u.InputTokens, u.InputAudioTokens, u.OutputTokens, u.OutputAudioTokens)
	if h.costErr != nil {
		return s + "，费用算不出：" + h.costErr.Error()
	}
	return s + fmt.Sprintf("，约 %.4f %s", h.cost, h.currency)
}

func runFiles(ins []fileInput, model, from, recPath string, tts bool) error {
	if recPath == "" {
		return errors.New("文件输入模式需要 -record <输出.jsonl>")
	}
	if model == "" {
		return errors.New("-model 不能为空")
	}
	// 仅加载 -model 指定的渠道模型，不在其他渠道里寻找替代品。
	profiles, entries := channel.Build([]channel.Channel{{
		ID: "dashscope", Driver: "dashscope", Models: []channel.Model{{ID: model}},
	}}, nil)
	if len(profiles) == 0 {
		return fmt.Errorf("请检查 DASHSCOPE_API_KEY 和模型名：%s", entries[0].Unavailable)
	}
	hooks := &usageHooks{}
	eng := engine.New(hooks)
	defer eng.Shutdown(context.Background())
	t, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: profiles})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := recordFiles(ctx, t, entries[0].Profile, ins, from, recPath, tts); err != nil {
		return err
	}
	fmt.Printf("录好：%s（%s）\n", recPath, hooks.summary())
	return nil
}

type lane struct {
	fileInput
	rate   int
	pcm    []byte
	frames chan contract.Frame
	track  ttsTrack
}

func recordFiles(parent context.Context, t *engine.Tenant, profile string, ins []fileInput, from, recPath string, tts bool) (result error) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	var rec *captionfeed.Recorder
	defer func() {
		cancel()
		wg.Wait()
		if rec != nil {
			result = errors.Join(result, rec.Close())
		}
	}()

	// 先检查各路需求、解码全部文件，避免到一半才发现某路不能用。
	models := pipeline.Models(t, nil)
	dir := filepath.Dir(recPath)
	base := strings.TrimSuffix(filepath.Base(recPath), filepath.Ext(recPath))
	h := captionfeed.Header{Note: "voxpipe -file，模型 " + strings.TrimPrefix(profile, "dashscope/")}
	lanes := make([]*lane, 0, len(ins))
	seen := map[string]bool{}
	for _, in := range ins {
		if seen[in.stream] {
			return fmt.Errorf("路名 %q 重复，请用 -file 路名:路径 分开", in.stream)
		}
		seen[in.stream] = true
		m, err := pipeline.Pick(models, profile, from, in.to, tts, pipeline.LanguageName)
		if err != nil {
			return err
		}
		pcm, err := decode(ctx, in.path, m.InputRate)
		if err != nil {
			return fmt.Errorf("%s: %w", in.path, err)
		}
		fmt.Printf("[%s] %s：%.1f 秒，译成 %s\n", in.stream, in.path, float64(len(pcm))/2/float64(m.InputRate), in.to)
		l := &lane{fileInput: in, rate: m.InputRate, pcm: pcm, frames: make(chan contract.Frame)}
		lanes = append(lanes, l)
		h.Streams = append(h.Streams, captionfeed.Stream{ID: in.stream, From: from, To: in.to})
		h.Audio = append(h.Audio, captionfeed.Audio{File: relTo(dir, in.path), Stream: in.stream, Kind: "input"})
		if tts {
			l.track.file = base + "." + in.stream + ".tts.wav"
			h.Audio = append(h.Audio, captionfeed.Audio{File: l.track.file, Stream: in.stream, Kind: "tts"})
		}
	}

	// 各路就绪后共用一个时间原点。开始前若有一路失败，取消其余流水线。
	ready := make(chan struct{}, len(lanes))
	ended := make(chan error, len(lanes))
	started := make(chan struct{})
	for _, l := range lanes {
		markReady := sync.OnceFunc(func() { ready <- struct{}{} })
		outputs := []pipeline.Output{pipeline.Captions("", func(c contract.Caption) {
			select {
			case <-ctx.Done():
				return
			case <-started:
			}
			rec.Record(l.stream, c)
			if c.Final {
				fmt.Printf("%7.2fs [%s/%s] %s\n", float64(rec.Since())/1000, l.stream, c.Role, c.Text)
			}
		})}
		if tts {
			outputs = append(outputs, l.track.output(started, func() int64 { return rec.Since() }))
		}
		p, err := pipeline.StartPlan(ctx, pipeline.Plan{
			Input:   pipeline.Frames(l.rate, l.frames),
			Process: pipeline.Translate(t, profile, from, l.to),
			Outputs: outputs,
			Status: func(s pipeline.Status) {
				if s.State == pipeline.StateRunning {
					markReady()
				}
			},
		})
		if err != nil {
			return fmt.Errorf("[%s] %w", l.stream, err)
		}
		wg.Go(func() {
			err := p.Wait()
			if err != nil {
				err = fmt.Errorf("[%s] %w", l.stream, err)
			}
			ended <- err
		})
	}
	timeout := time.After(20 * time.Second)
	for range lanes {
		select {
		case <-ready:
		case err := <-ended:
			return err
		case <-timeout:
			return errors.New("连接超时")
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}

	var err error
	if rec, err = captionfeed.Create(recPath, h); err != nil {
		return err
	}
	start := time.Now()
	close(started)
	for _, l := range lanes {
		wg.Go(func() { l.feed(ctx, start) })
	}
	for range lanes {
		if err := <-ended; err != nil {
			return err
		}
	}
	if tts {
		for _, l := range lanes {
			if err := l.track.write(filepath.Join(dir, l.track.file)); err != nil {
				return err
			}
		}
	}
	return nil
}

// feed 使用绝对播放时刻。关闭帧通道后流水线负责声明输入结束并收完最后的结果。
func (l *lane) feed(ctx context.Context, start time.Time) {
	defer close(l.frames)
	chunk := l.rate / 50 * 2
	for i := 0; i < len(l.pcm); i += chunk {
		ts := time.Duration(i/2) * time.Second / time.Duration(l.rate)
		if d := time.Until(start.Add(ts)); d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		}
		f := contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, TS: ts.Microseconds(), Data: l.pcm[i:min(i+chunk, len(l.pcm))]}
		select {
		case <-ctx.Done():
			return
		case l.frames <- f:
		}
	}
}

// decode 用 ffmpeg 把任意音频解成指定采样率的单声道 PCM16。环境变量 VOX_FFMPEG 可指定 ffmpeg 路径。
func decode(ctx context.Context, path string, rate int) ([]byte, error) {
	bin := os.Getenv("VOX_FFMPEG")
	if bin == "" {
		bin = "ffmpeg"
	}
	cmd := exec.CommandContext(ctx, bin, "-nostdin", "-v", "error", "-i", path, "-f", "s16le", "-ac", "1", "-ar", fmt.Sprint(rate), "-")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg 解码失败：%w", err)
	}
	return out, nil
}

func relTo(dir, path string) string {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if r, err := filepath.Rel(dir, abs); err == nil {
		return filepath.ToSlash(r)
	}
	return abs
}

// ttsTrack 把声音输出按到达时刻排成一条与快照同时间轴的音轨：模拟真实播放器——
// 到达时播放器空闲就从到达时刻开始放，否则排在上一段后面。
type ttsTrack struct {
	file    string
	rate    int
	started <-chan struct{}
	now     func() int64
	pcm     []byte
}

func (tr *ttsTrack) output(started <-chan struct{}, now func() int64) pipeline.Output {
	return pipeline.Output{Want: routing.Voice, Open: func(rate int) (contract.Sink, pipeline.Device, error) {
		tr.rate, tr.started, tr.now = rate, started, now
		return tr, nil, nil
	}}
}

func (tr *ttsTrack) Put(ctx context.Context, f contract.Frame) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-tr.started:
	}
	at := int(tr.now()*int64(tr.rate)/1000) * 2
	if at > len(tr.pcm) {
		tr.pcm = append(tr.pcm, make([]byte, at-len(tr.pcm))...)
	}
	tr.pcm = append(tr.pcm, f.Data...)
	return nil
}

func (tr *ttsTrack) write(path string) error {
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(36+len(tr.pcm)))
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], 1) // 单声道
	binary.LittleEndian.PutUint32(hdr[24:], uint32(tr.rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(tr.rate)*2)
	binary.LittleEndian.PutUint16(hdr[32:], 2)
	binary.LittleEndian.PutUint16(hdr[34:], 16)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], uint32(len(tr.pcm)))
	return os.WriteFile(path, append(hdr, tr.pcm...), 0o644)
}
