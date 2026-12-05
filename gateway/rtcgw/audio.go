package rtcgw

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/media/opus"
	"github.com/w23x0/Vox/media/resample"
)

// WebRTC 侧的音频固定为 48 kHz、20 ms 一包（opus/48000/2 是 SDP 里的写法，实际声道数跟模型走）。
const (
	rtcRate       = 48000
	frameDur      = 20 * time.Millisecond
	frameSamples  = rtcRate / 50 // 每声道 960
	maxConceal    = 25           // 一个缺口最多隐藏 500 ms，再长就不补了
	flushAfter    = 60 * time.Millisecond
	paceSlack     = 100 * time.Millisecond
	bitratePerCh  = 48000
	expectLossPct = 10 // 告诉编码器的预期丢包率，决定带内 FEC 冗余量
)

// defaultPCM 是模型没声明音频格式时内核侧用的格式。
var defaultPCM = contract.AudioFormat{Codec: contract.CodecPCM16, Rate: rtcRate, Channels: 1}

// pcmFormat 决定内核侧一路音频的格式。spec == nil 表示模型没声明能力，用默认格式；
// 声明了但这一路是 nil（比如纯文本模型不收音频）则返回 ok=false。
func pcmFormat(spec *contract.Spec, out bool) (f contract.AudioFormat, ok bool, err error) {
	if spec == nil {
		return defaultPCM, true, nil
	}
	p := spec.AudioIn
	if out {
		p = spec.AudioOut
	}
	if p == nil {
		return f, false, nil
	}
	f = *p
	if f.Codec != contract.CodecPCM16 {
		return f, false, fmt.Errorf("rtcgw: 模型的音频编码是 %q，WebRTC 网关只做 PCM16 ⇄ Opus", f.Codec)
	}
	if f.Rate == 0 {
		f.Rate = rtcRate
	}
	if f.Channels == 0 {
		f.Channels = 1
	}
	if f.Channels > 2 {
		return f, false, fmt.Errorf("rtcgw: 不支持 %d 声道", f.Channels)
	}
	return f, true, nil
}

// audioInStats 是一路输入音频的计数，测试和日志用。
type audioInStats struct {
	Delivered, Filled, Lost, Late uint64 // 来自 jitter
	Concealed, FEC                uint64 // 丢包隐藏的帧数（其中用 FEC 重建的）
	Frames                        uint64 // 送进内核的帧数
}

// audioIn：客户端的 Opus RTP → 排序 → 解码（丢包时 FEC/PLC）→ 重采样 → PCM16 帧送进会话。
type audioIn struct {
	sess   *engine.Session
	dec    *opus.Decoder
	rs     *resample.Resampler
	ch     int
	pcm    []int16
	conv   []int16
	seq    uint64
	baseTS uint32
	begun  bool
	stats  audioInStats
}

func runAudioIn(sess *engine.Session, tr *webrtc.TrackRemote, f contract.AudioFormat, wait time.Duration) (st audioInStats, err error) {
	dec, err := opus.NewDecoder(rtcRate, f.Channels)
	if err != nil {
		return st, err
	}
	defer dec.Close()
	rs, err := resample.New(rtcRate, f.Rate, f.Channels)
	if err != nil {
		return st, err
	}
	a := &audioIn{sess: sess, dec: dec, rs: rs, ch: f.Channels, pcm: make([]int16, rtcRate*120/1000*f.Channels)}

	ctx := sess.Context()
	pkts := make(chan *rtp.Packet, 64)
	go func() {
		defer close(pkts)
		for {
			p, _, err := tr.ReadRTP() // 每次返回新分配的包
			if err != nil {
				return // 连接关闭
			}
			select {
			case pkts <- p:
			case <-ctx.Done():
				return
			}
		}
	}()

	jb := newJitter(wait)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var rel []released
	defer func() { // 命名返回值：退出时把抖动缓冲的计数并进去
		st = a.stats
		st.Delivered, st.Filled, st.Lost, st.Late = jb.delivered, jb.filled, jb.lost, jb.late
	}()
	for {
		if d, ok := jb.deadline(); ok {
			timer.Reset(time.Until(d))
		}
		rel = rel[:0]
		select {
		case p, ok := <-pkts:
			if !ok {
				return st, nil
			}
			now := time.Now()
			rel = jb.expire(now, jb.push(p, now, rel))
		case now := <-timer.C:
			rel = jb.expire(now, rel)
		case <-ctx.Done():
			return st, nil
		}
		timer.Stop()
		for _, r := range rel {
			if a.packet(r) != nil {
				return st, nil // 会话已结束
			}
		}
	}
}

func (a *audioIn) packet(r released) error {
	p := r.pkt
	if !a.begun {
		a.baseTS, a.begun = p.Timestamp, true
	}
	n, err := opus.PacketSamples(p.Payload, rtcRate)
	if err != nil || n == 0 {
		return nil // 坏包 / 空包：当作没收到，下一个包的解码会自然衔接
	}
	if k := min(r.lost, maxConceal); k > 0 {
		// 丢了 k 个包：前 k-1 个做丢包隐藏，紧挨着本包的那个用本包携带的带内 FEC 重建。
		ts := p.Timestamp - uint32(k*n)
		for i := range k {
			frame := a.pcm[:n*a.ch]
			var m int
			if i == k-1 {
				m, err = a.dec.DecodeFEC(p.Payload, frame)
				a.stats.FEC++
			} else {
				m, err = a.dec.DecodePLC(frame)
			}
			if err != nil {
				break
			}
			a.stats.Concealed++
			if err := a.emit(frame[:m*a.ch], ts); err != nil {
				return err
			}
			ts += uint32(n)
		}
	}
	m, err := a.dec.Decode(p.Payload, a.pcm)
	if err != nil {
		return nil
	}
	return a.emit(a.pcm[:m*a.ch], p.Timestamp)
}

func (a *audioIn) emit(pcm []int16, ts uint32) error {
	a.conv = a.rs.Process(a.conv[:0], pcm)
	if len(a.conv) == 0 {
		return nil
	}
	a.seq++
	a.stats.Frames++
	return a.sess.Send(a.sess.Context(), contract.Frame{
		Kind:  contract.KindAudio,
		Seq:   a.seq,
		TS:    int64(ts-a.baseTS) * 1_000_000 / rtcRate, // uint32 减法自然处理回绕
		Codec: contract.CodecPCM16,
		Data:  pcmBytes(a.conv),
	})
}

// runAudioOut：会话输出的 PCM16 帧 → 重采样到 48 kHz → 切成 20 ms → Opus → 按实时节奏写 RTP。
//
// 模型（比如 TTS）常常比实时快得多地吐音频，一股脑塞给对端会被它的抖动缓冲丢掉，
// 所以这里按 20 ms 一包的节奏发；对端跟得上时也不额外加延迟。
// 一段话结尾不足 20 ms 的尾巴，在 flushAfter 内没有后续音频就补零发出。
func runAudioOut(ctx context.Context, out *webrtc.TrackLocalStaticSample, sub *hub.Subscription, f contract.AudioFormat) error {
	enc, err := opus.NewEncoder(rtcRate, f.Channels, opus.AppVoIP)
	if err != nil {
		return err
	}
	defer enc.Close()
	for _, e := range []error{
		enc.SetBitrate(bitratePerCh * f.Channels),
		enc.SetInbandFEC(true),
		enc.SetPacketLossPerc(expectLossPct),
	} {
		if e != nil {
			return e
		}
	}
	rs, err := resample.New(f.Rate, rtcRate, f.Channels)
	if err != nil {
		return err
	}
	frameLen := frameSamples * f.Channels
	var pend []int16
	pkt := make([]byte, opus.MaxPacket)
	var p pacer
	idle := time.NewTimer(time.Hour)
	idle.Stop()
	for {
		var flush <-chan time.Time
		if len(pend) > 0 {
			idle.Reset(flushAfter)
			flush = idle.C
		}
		select {
		case fr, ok := <-sub.C():
			if !ok {
				return nil
			}
			if fr.Codec != contract.CodecPCM16 {
				continue
			}
			pend = rs.Process(pend, pcmSamples(fr.Data))
		case <-flush:
			pend = append(pend, make([]int16, frameLen-len(pend)%frameLen)...)
		case <-ctx.Done():
			return nil
		}
		idle.Stop()
		off := 0
		for ; len(pend)-off >= frameLen; off += frameLen {
			n, err := enc.Encode(pend[off:off+frameLen], pkt)
			if err != nil {
				return err
			}
			if !p.wait(ctx) {
				return nil
			}
			// 写失败（连接已断）不退出：会话结束时订阅会关闭，循环自然结束。
			_ = out.WriteSample(media.Sample{Data: pkt[:n], Duration: frameDur}) // 打包器会拷贝载荷
		}
		pend = pend[:copy(pend, pend[off:])]
	}
}

// pacer 让包按 20 ms 的实时节奏发出。落后超过 paceSlack（比如中间停顿过）就重新对表，不补发。
type pacer struct{ next time.Time }

func (p *pacer) wait(ctx context.Context) bool {
	now := time.Now()
	if p.next.IsZero() || now.Sub(p.next) > paceSlack {
		p.next = now
	}
	if d := p.next.Sub(now); d > 0 {
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return false
		}
	}
	p.next = p.next.Add(frameDur)
	return true
}

func pcmBytes(s []int16) []byte {
	b := make([]byte, 2*len(s))
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

func pcmSamples(b []byte) []int16 {
	s := make([]int16, len(b)/2)
	for i := range s {
		s[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return s
}
