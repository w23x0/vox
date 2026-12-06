// Package resample 是纯 Go 的流式采样率转换：有理比 L/M 的多相 FIR，
// 原型滤波器为 Kaiser 窗 sinc。不依赖 cgo，内核任何地方都能用。
//
// 质量目标（语音/模型输入输出够用，不追求母带级）：
//   - 通带到 0.43 × min(输入, 输出) 采样率，例如 16 kHz 一侧通带到 6.9 kHz；
//   - 0.5 × min(…)（新的奈奎斯特频率）处起阻带衰减约 90 dB，降采样不混叠，升采样不留镜像；
//   - 每个相位单独归一化，直流增益严格为 1。
//
// 例：48k→16k 每个输出样本 245 次乘加，16k→48k 每个输出样本 82 次乘加。
package resample

import (
	"fmt"
	"math"
	"time"
)

const (
	passband = 0.43 // 通带边缘 / min(in, out)
	stopband = 0.50 // 阻带起点 / min(in, out)
	atten    = 90.0 // 阻带衰减（dB）
	maxPhase = 8192 // 相位数上限：L 再大说明两个采样率几乎互质，系数表会过大
)

// Resampler 是一路（可多声道交织）的流式转换器。不是并发安全的。
type Resampler struct {
	in, out, ch int
	l, m, k     int         // 升 L、降 M、每相位抽头数
	h           [][]float32 // h[p][j]：第 p 相位的第 j 个抽头（作用于 x[i0-j]）
	buf         [][]float32 // 每声道的输入历史 + 未消费输入
	idx         int         // 下一个输出对应的 x[i0] 在 buf 中的下标
	phase       int         // 下一个输出的相位
	latency     time.Duration
}

// New 创建 in Hz → out Hz、channels 声道的转换器。in == out 时 Process 原样拷贝。
func New(in, out, channels int) (*Resampler, error) {
	if in <= 0 || out <= 0 || channels <= 0 {
		return nil, fmt.Errorf("resample: 非法参数 %d→%d Hz × %d", in, out, channels)
	}
	r := &Resampler{in: in, out: out, ch: channels}
	if in == out {
		return r, nil
	}
	g := gcd(in, out)
	r.l, r.m = out/g, in/g
	if r.l > maxPhase {
		return nil, fmt.Errorf("resample: %d→%d Hz 的比值 %d/%d 过于复杂", in, out, r.l, r.m)
	}

	// 原型滤波器工作在 L×in 的虚拟采样率上，频率都用「周/样本」表示。
	lo := float64(min(in, out))
	proto := float64(r.l) * float64(in)
	fc := (passband + stopband) / 2 * lo / proto // 截止（-6 dB）
	tw := (stopband - passband) * lo / proto     // 过渡带宽
	// Kaiser 设计公式：长度和 β 由衰减与过渡带决定。
	n := int(math.Ceil((atten - 7.95) / (2.285 * 2 * math.Pi * tw)))
	r.k = (n + r.l - 1) / r.l
	n = r.k * r.l
	beta := 0.1102 * (atten - 8.7)
	i0b := besselI0(beta)
	center := float64(n-1) / 2

	r.h = make([][]float32, r.l)
	for p := range r.h {
		r.h[p] = make([]float32, r.k)
		var sum float64
		taps := make([]float64, r.k)
		for j := range taps {
			t := float64(p+j*r.l) - center
			w := besselI0(beta*math.Sqrt(max(0, 1-(t/center)*(t/center)))) / i0b
			taps[j] = 2 * fc * sinc(2*fc*t) * w
			sum += taps[j]
		}
		for j, v := range taps { // 每相位归一化：任何相位上直流增益都是 1
			r.h[p][j] = float32(v / sum)
		}
	}
	r.buf = make([][]float32, channels)
	for c := range r.buf {
		r.buf[c] = make([]float32, r.k-1, 4*r.k) // 前置 K-1 个零当作「开始之前的静音」
	}
	r.idx = r.k - 1
	// 群延迟 (N-1)/2 个原型样本 = (N-1)/(2L) 个输入样本。
	r.latency = time.Duration(center / proto * float64(time.Second))
	return r, nil
}

// Latency 返回转换器引入的固定延迟（滤波器群延迟）。
func (r *Resampler) Latency() time.Duration { return r.latency }

// Process 转换一段交织的 PCM16，结果追加到 dst 后返回。可以任意切块调用，
// 结果与一次性处理整段完全一致（块边界不产生瑕疵）。
func (r *Resampler) Process(dst, src []int16) []int16 {
	if r.in == r.out {
		return append(dst, src...)
	}
	frames := len(src) / r.ch
	for c := range r.buf {
		b := r.buf[c]
		for i := range frames {
			b = append(b, float32(src[i*r.ch+c]))
		}
		r.buf[c] = b
	}
	avail := len(r.buf[0])
	for r.idx < avail {
		h := r.h[r.phase]
		for c := range r.buf {
			x := r.buf[c][r.idx-r.k+1 : r.idx+1] // x[i0-K+1 … i0]
			var acc float32
			for j := range h {
				acc += h[j] * x[len(x)-1-j]
			}
			dst = append(dst, clip16(acc))
		}
		r.phase += r.m
		r.idx += r.phase / r.l
		r.phase %= r.l
	}
	// 丢掉以后不会再用到的历史，只保留 x[i0-K+1] 起的部分。
	if drop := min(r.idx-(r.k-1), avail); drop > 0 {
		for c := range r.buf {
			n := copy(r.buf[c], r.buf[c][drop:])
			r.buf[c] = r.buf[c][:n]
		}
		r.idx -= drop
	}
	return dst
}

// OutLen 估算处理 n 个输入帧（每声道样本）大约产出多少输出帧，用于预分配。
func (r *Resampler) OutLen(n int) int {
	if r.in == r.out {
		return n
	}
	return n*r.l/r.m + 1
}

func clip16(v float32) int16 {
	switch {
	case v >= 32767:
		return 32767
	case v <= -32768:
		return -32768
	case v >= 0:
		return int16(v + 0.5)
	default:
		return int16(v - 0.5)
	}
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// besselI0 是第一类零阶修正贝塞尔函数（级数展开，Kaiser 窗用）。
func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1; k < 64; k++ {
		term *= (x / 2) / float64(k)
		sum += term * term
		if term*term < sum*1e-16 {
			break
		}
	}
	return sum
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
