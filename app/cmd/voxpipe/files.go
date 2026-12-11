package main

// 文件输入模式：把音频文件按真实时间节奏直接喂给内核会话，不经过任何音频设备。
// 用来批量录字幕快照（-record），给观看平台提供可重复的回放数据。
//
// 每个 -file 是一路，多路同时开会话、同时起播，模拟程序声音和麦克风两条流水线交叠的真实场景。
// 音频按 20ms 一片、按绝对时刻送出（不累积漂移）——快照到达的时间节奏就是真实使用时的节奏，
// 这是观看平台判断「突发吐字」「改口」等显示行为的依据，所以不能快进喂。

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/queue"

	_ "github.com/w23x0/Vox/drivers/dashscope"
)

const (
	feedRate = 16000 // livetranslate 输入：16 kHz 单声道 PCM16
	ttsRate  = 24000 // livetranslate 声音输出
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
	for _, v := range raw {
		in := fileInput{stream: "listen", path: v}
		if s, p, ok := strings.Cut(v, ":"); ok && s != "" && !strings.ContainsAny(s, `/\.`) {
			in.stream, in.path = s, p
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
	key := os.Getenv("DASHSCOPE_API_KEY")
	if key == "" {
		return errors.New("DASHSCOPE_API_KEY 未设置")
	}

	// 先把所有输入解码成 16k 单声道 PCM，解码失败就不必去连模型。
	pcms := make([][]byte, len(ins))
	for i, in := range ins {
		pcm, err := decode(in.path)
		if err != nil {
			return fmt.Errorf("%s: %w", in.path, err)
		}
		pcms[i] = pcm
		fmt.Printf("[%s] %s：%.1f 秒，译成 %s\n", in.stream, in.path, float64(len(pcm))/2/feedRate, in.to)
	}

	cfg, _ := json.Marshal(map[string]string{"model": model, "api_key": key})
	hooks := &usageHooks{}
	eng := engine.New(hooks)
	defer eng.Shutdown(context.Background())
	t, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"live": {Driver: "dashscope", Config: cfg}}})
	if err != nil {
		return err
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	// 录制文件的头：各路信息和音轨（路径相对录制文件）。声音输出文件名事先定好，结束时写出。
	recDir, _ := filepath.Abs(filepath.Dir(recPath))
	base := strings.TrimSuffix(filepath.Base(recPath), filepath.Ext(recPath))
	h := captionfeed.Header{Note: "voxpipe -file，模型 " + model}
	for _, in := range ins {
		h.Streams = append(h.Streams, captionfeed.Stream{ID: in.stream, From: from, To: in.to})
		h.Audio = append(h.Audio, captionfeed.Audio{File: relTo(recDir, in.path), Stream: in.stream, Kind: "input"})
		if tts {
			h.Audio = append(h.Audio, captionfeed.Audio{File: base + "." + in.stream + ".tts.wav", Stream: in.stream, Kind: "tts"})
		}
	}

	// 每路一个会话：先全部连上，等都就绪后同时起播，这样各路时间轴一致。
	type lane struct {
		in    fileInput
		sess  *engine.Session
		ready chan struct{}
		tts   *ttsTrack
	}
	var rec *captionfeed.Recorder
	recReady := make(chan struct{})
	lanes := make([]*lane, len(ins))
	for i, in := range ins {
		params, _ := json.Marshal(map[string]string{"target_language": in.to, "source_language": from})
		sess, err := t.Open(ctx, engine.OpenOptions{Profile: "live", Mode: contract.Duplex, Params: params})
		if err != nil {
			return err
		}
		l := &lane{in: in, sess: sess, ready: make(chan struct{}), tts: &ttsTrack{}}
		lanes[i] = l
		audioSub := sess.Subscribe(queue.Reliable, 4096, contract.KindAudio)
		textSub := sess.Subscribe(queue.Reliable, 4096, contract.KindText, contract.KindControl)
		sess.Start()
		go func() {
			for f := range textSub.C() {
				switch {
				case f.IsControl(contract.CtlReady):
					close(l.ready)
				case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
					var c contract.Caption
					if json.Unmarshal(f.Data, &c) != nil {
						continue
					}
					<-recReady // 模型只会在收到音频后出字幕，这里不会真的等
					rec.Record(in.stream, c)
					if c.Final {
						fmt.Printf("%7.2fs [%s/%s] %s\n", float64(rec.Since())/1000, in.stream, c.Role, c.Text)
					}
				}
			}
		}()
		go func() {
			for f := range audioSub.C() {
				<-recReady
				l.tts.add(rec.Since(), f.Data)
			}
		}()
	}
	for _, l := range lanes {
		select {
		case <-l.ready:
		case <-l.sess.Done():
			return fmt.Errorf("[%s] 连接失败：%v", l.in.stream, l.sess.Err())
		case <-time.After(20 * time.Second):
			return fmt.Errorf("[%s] 连接超时", l.in.stream)
		}
	}

	if rec, err = captionfeed.Create(recPath, h); err != nil {
		return err
	}
	close(recReady)
	start := time.Now()
	for i, l := range lanes {
		go feed(ctx, l.sess, pcms[i], start)
	}
	for _, l := range lanes {
		<-l.sess.Done()
		if err := l.sess.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "[%s] 会话结束：%v\n", l.in.stream, err)
		}
	}
	if err := rec.Close(); err != nil {
		return err
	}
	if tts {
		for _, l := range lanes {
			p := filepath.Join(recDir, base+"."+l.in.stream+".tts.wav")
			if err := l.tts.write(p); err != nil {
				return err
			}
		}
	}
	fmt.Printf("录好：%s（%s）\n", recPath, hooks.summary())
	return nil
}

// feed 按真实时间节奏送音频，送完声明输入结束（driver 随后发 session.finish，等最后的结果出完）。
func feed(ctx context.Context, sess *engine.Session, pcm []byte, start time.Time) {
	defer sess.CloseInput()
	const chunk = feedRate * 2 / 50 // 20ms
	for i := 0; i*chunk < len(pcm); i++ {
		if d := time.Until(start.Add(time.Duration(i) * 20 * time.Millisecond)); d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		}
		end := min((i+1)*chunk, len(pcm))
		_ = sess.Send(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm[i*chunk : end]})
	}
}

// decode 用 ffmpeg 把任意音频解成 16k 单声道 PCM16。环境变量 VOX_FFMPEG 可指定 ffmpeg 路径。
func decode(path string) ([]byte, error) {
	bin := os.Getenv("VOX_FFMPEG")
	if bin == "" {
		bin = "ffmpeg"
	}
	cmd := exec.Command(bin, "-nostdin", "-v", "error", "-i", path, "-f", "s16le", "-ac", "1", "-ar", fmt.Sprint(feedRate), "-")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg 解码失败：%w", err)
	}
	return out, nil
}

func relTo(dir, path string) string {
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
	mu  sync.Mutex
	pcm []byte // 24k 单声道 PCM16，下标 0 ＝ t=0
}

func (tr *ttsTrack) add(atMs int64, data []byte) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	at := int(atMs*ttsRate/1000) * 2
	if at > len(tr.pcm) {
		tr.pcm = append(tr.pcm, make([]byte, at-len(tr.pcm))...)
	}
	tr.pcm = append(tr.pcm, data...)
}

func (tr *ttsTrack) write(path string) error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(36+len(tr.pcm)))
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], 1) // 单声道
	binary.LittleEndian.PutUint32(hdr[24:], ttsRate)
	binary.LittleEndian.PutUint32(hdr[28:], ttsRate*2)
	binary.LittleEndian.PutUint16(hdr[32:], 2)
	binary.LittleEndian.PutUint16(hdr[34:], 16)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], uint32(len(tr.pcm)))
	return os.WriteFile(path, append(hdr, tr.pcm...), 0o644)
}
