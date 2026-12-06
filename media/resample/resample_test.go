package resample

import (
	"math"
	"testing"
)

func tone(rate int, freq, amp float64, n int) []int16 {
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(math.Round(amp * math.Sin(2*math.Pi*freq*float64(i)/float64(rate))))
	}
	return s
}

// fit 用最小二乘把 x 拟合成 a·sin + b·cos（频率已知），返回拟合幅度和信噪比（dB）。
// 残差里包含了混叠、镜像、谐波、量化噪声等一切非目标成分。
func fit(x []int16, rate int, freq float64) (amp, snr float64) {
	var ss, cc, sc, xs, xc float64
	for i, v := range x {
		w := 2 * math.Pi * freq * float64(i) / float64(rate)
		s, c := math.Sin(w), math.Cos(w)
		ss += s * s
		cc += c * c
		sc += s * c
		xs += float64(v) * s
		xc += float64(v) * c
	}
	det := ss*cc - sc*sc
	a := (xs*cc - xc*sc) / det
	b := (xc*ss - xs*sc) / det
	var sig, res float64
	for i, v := range x {
		w := 2 * math.Pi * freq * float64(i) / float64(rate)
		y := a*math.Sin(w) + b*math.Cos(w)
		sig += y * y
		res += (float64(v) - y) * (float64(v) - y)
	}
	return math.Hypot(a, b), 10 * math.Log10(sig/res)
}

func rms(x []int16) float64 {
	var s float64
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(x)))
}

func run(t *testing.T, in, out int, src []int16) []int16 {
	t.Helper()
	r, err := New(in, out, 1)
	if err != nil {
		t.Fatal(err)
	}
	return r.Process(nil, src)
}

// 去掉滤波器起振段和尾部，只看稳态。
func steady(x []int16, rate int) []int16 { return x[rate/10 : len(x)-rate/10] }

func TestToneSNR(t *testing.T) {
	cases := []struct {
		in, out int
		freq    float64
	}{
		{48000, 16000, 1000}, {16000, 48000, 1000},
		{48000, 24000, 3000}, {24000, 48000, 3000},
		{44100, 48000, 1000}, {48000, 44100, 5000},
		{48000, 16000, 6500}, // 接近通带边缘
	}
	for _, c := range cases {
		y := steady(run(t, c.in, c.out, tone(c.in, c.freq, 10000, c.in)), c.out)
		amp, snr := fit(y, c.out, c.freq)
		gain := 20 * math.Log10(amp/10000)
		t.Logf("%5d→%5d Hz  %4.0f Hz 正弦：增益 %+.3f dB，SNR %.1f dB", c.in, c.out, c.freq, gain, snr)
		if math.Abs(gain) > 0.1 {
			t.Errorf("通带增益偏差 %.3f dB", gain)
		}
		if snr < 75 { // 幅度 10000 时 16 位量化本身的上限约 85 dB
			t.Errorf("SNR %.1f dB 太低", snr)
		}
	}
}

// 降采样时高于新奈奎斯特频率的成分必须被滤掉，而不是折叠回来。
func TestAliasRejection(t *testing.T) {
	for _, f := range []float64{8500, 10000, 15000, 20000} {
		y := steady(run(t, 48000, 16000, tone(48000, f, 20000, 48000)), 16000)
		db := 20 * math.Log10(rms(y)/(20000/math.Sqrt2))
		if math.IsInf(db, -1) {
			t.Logf("48k→16k  %5.0f Hz 正弦残留低于 16 位量化（输出全为 0）", f)
		} else {
			t.Logf("48k→16k  %5.0f Hz 正弦残留 %.1f dB", f, db)
		}
		if db > -80 {
			t.Errorf("%v Hz 混叠残留 %.1f dB，应低于 -80 dB", f, db)
		}
	}
}

// 分块大小不影响结果：块边界没有接缝。
func TestChunkingIsSeamless(t *testing.T) {
	src := tone(48000, 440, 12000, 48000)
	for i := range src { // 叠一点噪声样式的高频，免得只测到平滑信号
		src[i] += int16((i * 7919 % 2001) - 1000)
	}
	for _, rates := range [][2]int{{48000, 16000}, {16000, 48000}, {44100, 48000}} {
		whole := run(t, rates[0], rates[1], src)
		r, _ := New(rates[0], rates[1], 1)
		var got []int16
		for off, n := 0, 1; off < len(src); n = n%997 + 13 {
			end := min(off+n, len(src))
			got = r.Process(got, src[off:end])
			off = end
		}
		if len(got) != len(whole) {
			t.Fatalf("%v: 分块输出 %d 个样本，整段 %d 个", rates, len(got), len(whole))
		}
		for i := range got {
			if got[i] != whole[i] {
				t.Fatalf("%v: 第 %d 个样本不一致 %d != %d", rates, i, got[i], whole[i])
			}
		}
	}
}

func TestStereoChannelsIndependent(t *testing.T) {
	l := tone(48000, 500, 8000, 48000)
	rt := tone(48000, 2000, 8000, 48000)
	st := make([]int16, 0, 2*len(l))
	for i := range l {
		st = append(st, l[i], rt[i])
	}
	r, _ := New(48000, 24000, 2)
	y := r.Process(nil, st)
	var yl, yr []int16
	for i := 0; i+1 < len(y); i += 2 {
		yl, yr = append(yl, y[i]), append(yr, y[i+1])
	}
	for _, c := range []struct {
		x    []int16
		freq float64
	}{{yl, 500}, {yr, 2000}} {
		if _, snr := fit(steady(c.x, 24000), 24000, c.freq); snr < 75 {
			t.Errorf("%v Hz 声道 SNR %.1f dB", c.freq, snr)
		}
	}
}

func TestLatencyAndLength(t *testing.T) {
	r, _ := New(48000, 16000, 1)
	y := r.Process(nil, make([]int16, 48000))
	if len(y) != 16000 {
		t.Errorf("1 秒 48k 输入应得 16000 个输出，得到 %d", len(y))
	}
	if l := r.Latency(); l <= 0 || l > 5e6 {
		t.Errorf("延迟 %v 不合理", l)
	}
	t.Logf("48k→16k 延迟 %v", r.Latency())
}
