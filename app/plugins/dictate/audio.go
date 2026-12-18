package main

import (
	"encoding/binary"
	"math"
	"sort"
)

// cleanPCM 整理整段 16 位单声道 PCM：自动增益和裁掉首尾静音。
// 规则与旧核心的 audioproc.go 一致，插件进程本地完成，送出的只有整理后的整段录音。
const (
	agcTargetDB   = -20.0
	agcMaxGainDB  = 30.0
	agcMinGainDB  = -6.0
	agcFloorDB    = -55.0
	agcSpeechDB   = -45.0
	agcAboveNoise = 10.0
	agcLimit      = 0.891
	agcBlockMs    = 10
	agcHoldMs     = 200
	agcSmoothMs   = 30
	trimPadMs     = 200
)

func dbToLin(db float64) float64 { return math.Pow(10, db/20) }

func cleanPCM(pcm []byte, rate int) []byte {
	n := len(pcm) / 2
	block := max(1, rate*agcBlockMs/1000)
	if n < block {
		return append([]byte(nil), pcm...)
	}
	sample := func(i int) float64 {
		return float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
	}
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
	gain := 1.0
	if count > 0 {
		speech := math.Sqrt(power / float64(count))
		gain = min(max(dbToLin(agcTargetDB)/speech, dbToLin(agcMinGainDB)), dbToLin(agcMaxGainDB))
	}
	hold := agcHoldMs / agcBlockMs
	near := make([]bool, nb)
	for b := range nb {
		if active[b] {
			for k := max(0, b-hold); k <= min(nb-1, b+hold); k++ {
				near[k] = true
			}
		}
	}
	start, stop := 0, n
	if first >= 0 {
		pad := rate * trimPadMs / 1000
		start = max(0, first*block-pad)
		stop = min(n, (last+1)*block+pad)
	}
	out := make([]byte, 2*(stop-start))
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

func softLimit(x float64) float64 {
	if math.Abs(x) <= 0.5 {
		return x
	}
	const span = agcLimit - 0.5
	return math.Copysign(0.5+span*math.Tanh((math.Abs(x)-0.5)/span), x)
}
