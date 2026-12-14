package desktop

import (
	"encoding/binary"
	"math"
	"sort"
)

// 整段识别前的录音整理（Settings.CleanAudio，缺省开）：自动增益 + 裁掉首尾静音。参数照 dictate（src/audio/agc.rs、vad.rs）：
// 目标电平 −20 dBFS、最多抬 30 dB、最多压 6 dB、−55 dBFS 以下当底噪不抬、输出过软限幅（|x| > 0.5 才起作用，压到 −1 dBFS 以内）；
// 和 dictate 一样先调增益再裁静音（反过来很轻的真话会被当成静音裁掉）。
//
// 和 dictate 不同的地方：dictate 按 10 ms 块边录边追目标电平，说话间的停顿里增益会慢慢抬上去，把底噪放大成嘶声。
// 这里拿到的是整段录音，所以整段只用一个增益（按说话部分的平均电平算），停顿（前后 200 ms 内没有说话的块）
// 只降不抬，底噪不会被放大；只在说话的块之间平滑过渡，不会一抬一压地「喘」。
//
// 只用于整段识别（transcribe.WAV）：边说边出字送的是原始录音，预览不等它。保留的录音也存原始录音，
// 重新识别时按当时的设置再整理一次，所以不会叠加两次增益。关掉开关时送出的和录下的逐字节一样。
const (
	agcTargetDB   = -20.0
	agcMaxGainDB  = 30.0
	agcMinGainDB  = -6.0
	agcFloorDB    = -55.0 // 低于它当底噪
	agcSpeechDB   = -45.0 // dictate 的语音门限：底噪更高时，用它当说话的门限
	agcAboveNoise = 10.0  // 比估计的底噪高这么多才算说话
	agcLimit      = 0.891 // −1 dBFS
	agcBlockMs    = 10
	agcHoldMs     = 200 // 说话前后这么久仍按说话算（辅音、尾音很轻）
	agcSmoothMs   = 30  // 增益变化（按 dB）的时间常数
	trimPadMs     = 200 // 裁静音时前后留的余量（dictate 留 100 ms；多留一点，宁可多送一点静音也不吞字）
)

func dbToLin(db float64) float64 { return math.Pow(10, db/20) }

// cleanPCM 整理一段 16 位单声道 PCM，返回新的切片（不改 pcm）。
func cleanPCM(pcm []byte, rate int) []byte {
	n := len(pcm) / 2
	block := max(1, rate*agcBlockMs/1000)
	if n < block {
		return append([]byte(nil), pcm...)
	}
	// 两遍都直接读原始 PCM。20 分钟的 16 kHz 录音无需再分配约 146 MiB 的浮点副本。
	sample := func(i int) float64 {
		return float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
	}

	// 每 10 ms 一块的电平。
	nb := (n + block - 1) / block
	rms := make([]float64, nb)
	for b := range nb {
		begin, end := b*block, min(n, (b+1)*block)
		var s float64
		for i := begin; i < end; i++ {
			v := sample(i)
			s += v * v
		}
		rms[b] = math.Sqrt(s / float64(end-begin))
	}
	// 底噪按最安静的 10% 估；说话的门限比底噪高 10 dB，但不高于 dictate 的 −45 dBFS，也不低于 −55 dBFS。
	sorted := append([]float64(nil), rms...)
	sort.Float64s(sorted)
	noise := sorted[nb/10]
	thr := max(dbToLin(agcFloorDB), min(noise*dbToLin(agcAboveNoise), dbToLin(agcSpeechDB)))
	active := make([]bool, nb)
	var power float64
	first, last, count := -1, -1, 0
	for b, r := range rms {
		if r >= thr {
			active[b] = true
			power += r * r
			count++
			if first < 0 {
				first = b
			}
			last = b
		}
	}
	// 整段一个增益：把说话部分的平均电平拉到目标。没有说话的块（只有底噪）不抬，只靠限幅防削波。
	gain := 1.0
	if count > 0 {
		speech := math.Sqrt(power / float64(count))
		gain = min(max(dbToLin(agcTargetDB)/speech, dbToLin(agcMinGainDB)), dbToLin(agcMaxGainDB))
	}
	// 停顿：前后 agcHoldMs 内都没有说话的块不抬增益（gain < 1 时照样压）。
	hold := agcHoldMs / agcBlockMs
	near := make([]bool, nb)
	for b := range nb {
		if active[b] {
			for k := max(0, b-hold); k <= min(nb-1, b+hold); k++ {
				near[k] = true
			}
		}
	}
	// 裁首尾静音，前后各留 trimPadMs。找不到说话就不裁。
	start, stop := 0, n
	if first >= 0 {
		pad := rate * trimPadMs / 1000
		start = max(0, first*block-pad)
		stop = min(n, (last+1)*block+pad)
	}
	out := make([]byte, 2*(stop-start))
	// 增益按 dB 平滑过渡，块内线性插值。
	coef := 1 - math.Exp(-float64(agcBlockMs)/agcSmoothMs)
	gainDB := 20 * math.Log10(gain)
	want := func(b int) float64 {
		if near[b] {
			return gainDB
		}
		return min(gainDB, 0)
	}
	g := want(0)
	for b := range nb {
		from := dbToLin(g)
		g += (want(b) - g) * coef
		end := min(n, (b+1)*block)
		step := (dbToLin(g) - from) / float64(end-b*block)
		begin := max(b*block, start)
		cur := from + float64(begin-b*block)*step
		for i := begin; i < min(end, stop); i++ {
			cur += step
			v := math.Round(softLimit(sample(i)*cur) * 32768)
			binary.LittleEndian.PutUint16(out[2*(i-start):], uint16(int16(v)))
		}
	}
	return out
}

// softLimit：小信号原样，大信号平滑压到 ±agcLimit 以内（照 dictate）。
func softLimit(x float64) float64 {
	if math.Abs(x) <= 0.5 {
		return x
	}
	// 只压超过 0.5 的部分，让分界处的振幅和斜率都连续。
	const span = agcLimit - 0.5
	return math.Copysign(0.5+span*math.Tanh((math.Abs(x)-0.5)/span), x)
}
