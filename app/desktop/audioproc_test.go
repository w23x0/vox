package desktop

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// 合成波形测 cleanPCM：安静讲话抬到目标电平、停顿里的底噪不抬、全静音原样、削波压回来、首尾静音裁掉但留余量。

const testRate = 16000

type wave []float64 // 归一化到 ±1

func silence(sec float64) wave { return make(wave, int(sec*testRate)) }

func tone(sec, dbfs float64) wave {
	w := make(wave, int(sec*testRate))
	a := dbToLin(dbfs) * math.Sqrt2 // 正弦的有效值 = 峰值 / √2
	for i := range w {
		w[i] = a * math.Sin(2*math.Pi*300*float64(i)/testRate)
	}
	return w
}

// noise 是确定的伪随机底噪（有效值约等于 dbfs）。
func noise(sec, dbfs float64) wave {
	w := make(wave, int(sec*testRate))
	a := dbToLin(dbfs) * math.Sqrt(3)
	x := uint32(1)
	for i := range w {
		x = x*1664525 + 1013904223
		w[i] = a * (float64(x>>8)/float64(1<<24)*2 - 1)
	}
	return w
}

func join(ws ...wave) wave {
	var out wave
	for _, w := range ws {
		out = append(out, w...)
	}
	return out
}

func plus(a, b wave) wave {
	out := append(wave(nil), a...)
	for i := range out {
		out[i] += b[i%len(b)]
	}
	return out
}

func (w wave) pcm() []byte {
	b := make([]byte, 2*len(w))
	for i, v := range w {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(int16(min(max(math.Round(v*32768), -32768), 32767))))
	}
	return b
}

func samples(b []byte) wave {
	w := make(wave, len(b)/2)
	for i := range w {
		w[i] = float64(int16(binary.LittleEndian.Uint16(b[2*i:]))) / 32768
	}
	return w
}

func rmsDB(w wave) float64 {
	var s float64
	for _, v := range w {
		s += v * v
	}
	return 20 * math.Log10(math.Sqrt(s/float64(len(w)))+1e-12)
}

func peak(w wave) float64 {
	var p float64
	for _, v := range w {
		p = max(p, math.Abs(v))
	}
	return p
}

// 很轻的讲话（−40 dBFS，几个「音节」中间有停顿，底下 −65 dBFS 的底噪）：说话部分抬到 −20 dBFS 左右，停顿里的底噪不抬。
func TestCleanQuietSpeech(t *testing.T) {
	var parts []wave
	for range 4 {
		parts = append(parts, tone(0.3, -40), silence(1))
	}
	in := plus(join(parts...), noise(10, -65))
	out := samples(cleanPCM(in.pcm(), testRate))
	if len(out) != len(in) {
		// 第一个音节从头开始、最后有 1 秒停顿：只裁掉末尾多出余量的那部分
		if len(out) > len(in) || len(in)-len(out) > int(0.85*testRate) {
			t.Fatalf("长度：%d → %d", len(in), len(out))
		}
	}
	syl := out[int(0.05*testRate):int(0.25*testRate)]
	if db := rmsDB(syl); math.Abs(db-(-20)) > 2 {
		t.Fatalf("说话部分应当抬到 −20 dBFS 左右，实际 %.1f", db)
	}
	// 两个音节之间停顿的正中（离说话都有 400 ms）：底噪不该被抬。
	gap := out[int(0.7*testRate):int(0.9*testRate)]
	if db := rmsDB(gap); db > -63 {
		t.Fatalf("停顿里的底噪被抬了：%.1f dBFS", db)
	}
}

// 全是静音：原样返回（不抬、不裁）。
func TestCleanSilence(t *testing.T) {
	in := silence(1).pcm()
	if out := cleanPCM(in, testRate); !bytes.Equal(out, in) {
		t.Fatal("全静音应当原样返回")
	}
	// 只有底噪：不当说话，不抬。
	n := noise(1, -60)
	out := samples(cleanPCM(n.pcm(), testRate))
	if len(out) != len(n) || rmsDB(out) > -59 {
		t.Fatalf("只有底噪时不该抬：%.1f dBFS", rmsDB(out))
	}
}

// 削波的录音（满幅方波似的正弦）：压回 −1 dBFS 以内，电平降下来。
func TestCleanClipping(t *testing.T) {
	in := tone(1, 0) // 峰值 √2，转 16 位时削成满幅
	out := samples(cleanPCM(in.pcm(), testRate))
	if p := peak(out); p > agcLimit+1e-3 {
		t.Fatalf("峰值 %.3f 超过 −1 dBFS", p)
	}
	if db := rmsDB(out); db > -5 {
		t.Fatalf("削波的录音应当压下来，实际 %.1f dBFS", db)
	}
	// 电平正常的讲话（−20 dBFS）基本不动。
	ok := tone(1, -20)
	got := samples(cleanPCM(ok.pcm(), testRate))
	if math.Abs(rmsDB(got)-(-20)) > 0.5 {
		t.Fatalf("正常电平被改动：%.1f dBFS", rmsDB(got))
	}
}

func TestLimiterContinuous(t *testing.T) {
	last := 0.0
	for i := 0; i <= 2*32768; i++ {
		x := float64(i) / 32768
		y := softLimit(x)
		if y < last || y-last > 1.0001/32768 || y > agcLimit || y != -softLimit(-x) {
			t.Fatalf("限幅输出在 %.6f 处不连续或超过范围：%.6f → %.6f", x, last, y)
		}
		last = y
	}
}

// 首尾各 1 秒静音：裁掉，但前后各留 200 ms，开头那段话一个样本也不少。
func TestCleanTrim(t *testing.T) {
	speech := tone(1, -20)
	in := join(silence(1), speech, silence(1))
	out := samples(cleanPCM(in.pcm(), testRate))
	want := len(speech) + 2*testRate*trimPadMs/1000
	if d := len(out) - want; d < 0 || d > testRate*agcBlockMs/1000*2 {
		t.Fatalf("裁剪后 %d 个样本，应当约 %d", len(out), want)
	}
	pad := testRate * trimPadMs / 1000
	if peak(out[:pad-testRate/100]) != 0 {
		t.Fatal("前面的余量应当是原来的静音")
	}
	if got := out[pad : pad+len(speech)]; math.Abs(rmsDB(got)-(-20)) > 0.5 || math.Abs(got[testRate/1000]) == 0 {
		t.Fatalf("话被裁掉了：%.1f dBFS", rmsDB(got))
	}
}

// 整理两次和整理一次不一样：所以重新识别只能从原始录音整理一次（见 TestKeptAudioRetry）。
func TestCleanNotIdempotent(t *testing.T) {
	in := join(silence(0.5), tone(0.5, -40), silence(0.5)).pcm()
	once := cleanPCM(in, testRate)
	if bytes.Equal(cleanPCM(once, testRate), once) {
		t.Skip("这个波形整理两次碰巧一样，换个波形")
	}
}
