package opus

import (
	"errors"
	"math"
	"testing"
)

func TestUnavailableIsExplicit(t *testing.T) {
	if Available {
		t.Skip("本构建带 libopus")
	}
	if _, err := NewEncoder(48000, 1, AppVoIP); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("桩实现应返回 ErrUnavailable，得到 %v", err)
	}
	if _, err := NewDecoder(48000, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("桩实现应返回 ErrUnavailable，得到 %v", err)
	}
}

// 编一段 1 kHz 正弦再解回来：长度、能量、频率都要对得上。
func TestRoundTrip(t *testing.T) {
	if !Available {
		t.Skip("本构建没有 libopus")
	}
	t.Logf("libopus %s", Version())
	const rate, frame = 48000, 960
	enc, err := NewEncoder(rate, 1, AppAudio)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	if err := enc.SetBitrate(96000); err != nil {
		t.Fatal(err)
	}
	dec, err := NewDecoder(rate, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	look, _ := enc.Lookahead()

	var src, got []int16
	pkt := make([]byte, MaxPacket)
	pcm := make([]int16, rate*120/1000)
	for f := range 100 {
		in := make([]int16, frame)
		for i := range in {
			n := f*frame + i
			in[i] = int16(10000 * math.Sin(2*math.Pi*1000*float64(n)/rate))
		}
		src = append(src, in...)
		n, err := enc.Encode(in, pkt)
		if err != nil {
			t.Fatal(err)
		}
		if ns, _ := PacketSamples(pkt[:n], rate); ns != frame {
			t.Fatalf("包内样本数 %d，应为 %d", ns, frame)
		}
		m, err := dec.Decode(pkt[:n], pcm)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, pcm[:m]...)
	}
	if len(got) != len(src) {
		t.Fatalf("解出 %d 个样本，送入 %d 个", len(got), len(src))
	}
	// 解码输出相对输入延迟 lookahead 个样本；对齐后比较。
	var sig, noise float64
	for i := rate / 10; i < len(src)-look; i++ {
		d := float64(got[i+look]) - float64(src[i])
		sig += float64(src[i]) * float64(src[i])
		noise += d * d
	}
	snr := 10 * math.Log10(sig/noise)
	t.Logf("lookahead %d 样本，96 kb/s 正弦 SNR %.1f dB", look, snr)
	if snr < 20 {
		t.Errorf("SNR %.1f dB 太低", snr)
	}

	// 丢包隐藏与 FEC 接口可用，输出长度等于请求的帧长。
	if n, err := dec.DecodePLC(pcm[:frame]); err != nil || n != frame {
		t.Fatalf("PLC: n=%d err=%v", n, err)
	}
	n, _ := enc.Encode(src[:frame], pkt)
	if m, err := dec.DecodeFEC(pkt[:n], pcm[:frame]); err != nil || m != frame {
		t.Fatalf("FEC: n=%d err=%v", m, err)
	}
}

func TestRejectsBadFormat(t *testing.T) {
	if !Available {
		t.Skip("本构建没有 libopus")
	}
	if _, err := NewEncoder(44100, 1, AppVoIP); err == nil {
		t.Error("44.1 kHz 应被拒绝")
	}
	if _, err := NewDecoder(48000, 3); err == nil {
		t.Error("3 声道应被拒绝")
	}
}
