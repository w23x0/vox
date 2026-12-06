package rtcgw

// 这里的测试都是真连接：一个 Pion 端点当客户端，经 HTTP 信令连到网关，网关后面是真实的引擎 + echo driver。
// 音频测试需要 libopus（cgo 构建）；丢包测试用 Pion 的虚拟网络（transport/vnet）在路由器上随机丢 RTP 包。

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/media/opus"
)

func echoProfile(rate int) engine.Profile {
	if rate == 0 {
		return engine.Profile{Driver: "echo"} // 不声明 Spec：内核侧默认 48 kHz
	}
	cfg, _ := json.Marshal(map[string]any{"audio": map[string]any{"codec": "pcm16", "rate": rate, "channels": 1}})
	return engine.Profile{Driver: "echo", Config: cfg}
}

func testEngine(t *testing.T) *engine.Engine {
	t.Helper()
	eng := engine.New(nil)
	_, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo":    echoProfile(0),
		"echo16k": echoProfile(16000),
		"echo24k": echoProfile(24000),
		"echo44k": echoProfile(44100), // 不是 Opus 原生采样率，走任意比值重采样
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	})
	return eng
}

func startGateway(t *testing.T, eng *engine.Engine, cfg Config) string {
	t.Helper()
	g, err := New(gateway.HeaderResolver(eng, "local"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv.URL
}

// peer 是测试客户端：同样的 Pion 拦截器配置（NACK/报告/TWCC），发一路 Opus，收网关发回的 RTP。
type peer struct {
	pc  *webrtc.PeerConnection
	out *webrtc.TrackLocalStaticSample
	dc  *webrtc.DataChannel

	mu   sync.Mutex
	got  []arrival
	msgs []string
}

func dial(t *testing.T, url, profile string, cfg Config, withAudio bool) (*peer, int, string) {
	t.Helper()
	api, err := newAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	p := &peer{pc: pc}
	if withAudio {
		p.out, _ = webrtc.NewTrackLocalStaticSample(opusCodec, "audio", "client")
		sender, err := pc.AddTrack(p.out)
		if err != nil {
			t.Fatal(err)
		}
		go drainRTCP(sender.Read)
	}
	p.dc, _ = pc.CreateDataChannel("ctl", nil)
	p.dc.OnMessage(func(m webrtc.DataChannelMessage) {
		p.mu.Lock()
		p.msgs = append(p.msgs, string(m.Data))
		p.mu.Unlock()
	})
	dcOpen := make(chan struct{})
	p.dc.OnOpen(func() { close(dcOpen) })
	pc.OnTrack(func(tr *webrtc.TrackRemote, rx *webrtc.RTPReceiver) {
		go drainRTCP(rx.Read)
		go func() {
			for {
				pkt, _, err := tr.ReadRTP()
				if err != nil {
					return
				}
				p.mu.Lock()
				p.got = append(p.got, arrival{pkt: pkt, at: time.Now()})
				p.mu.Unlock()
			}
		}()
	})
	connected := make(chan struct{})
	var once sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	body, _ := json.Marshal(pc.LocalDescription())
	resp, err := http.Post(url+"/v1/rtc/offer?profile="+profile, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return nil, resp.StatusCode, b.String()
	}
	var ans webrtc.SessionDescription
	if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil {
		t.Fatal(err)
	}
	if err := pc.SetRemoteDescription(ans); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []chan struct{}{connected, dcOpen} {
		select {
		case <-ch:
		case <-time.After(15 * time.Second):
			t.Fatal("连接超时")
		}
	}
	return p, resp.StatusCode, ""
}

// send 像浏览器一样：48 kHz 单声道、20 ms 一包、AppVoIP + 带内 FEC，按实时节奏发出。
func (p *peer) send(t *testing.T, pcm []int16) {
	t.Helper()
	enc, err := opus.NewEncoder(rtcRate, 1, opus.AppVoIP)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	_ = enc.SetBitrate(48000)
	_ = enc.SetInbandFEC(true)
	_ = enc.SetPacketLossPerc(10)
	buf := make([]byte, opus.MaxPacket)
	tick := time.NewTicker(frameDur)
	defer tick.Stop()
	for off := 0; off+frameSamples <= len(pcm); off += frameSamples {
		n, err := enc.Encode(pcm[off:off+frameSamples], buf)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.out.WriteSample(media.Sample{Data: buf[:n], Duration: frameDur}); err != nil {
			t.Fatal(err)
		}
		<-tick.C
	}
}

// received 把收到的包按到达时间过一遍同样的抖动缓冲，解码（丢包处做 FEC/PLC），返回 PCM 和完整率统计。
func (p *peer) received(t *testing.T) (pcm []int16, delivered, lost uint64) {
	t.Helper()
	p.mu.Lock()
	arr := append([]arrival(nil), p.got...)
	p.mu.Unlock()
	j := newJitter(defaultJitter)
	var rel []released
	for _, a := range arr {
		rel = j.expire(a.at, j.push(a.pkt, a.at, rel))
	}
	rel = j.expire(time.Now().Add(time.Hour), rel)
	dec, err := opus.NewDecoder(rtcRate, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	buf := make([]int16, rtcRate*120/1000)
	for _, r := range rel {
		n, err := opus.PacketSamples(r.pkt.Payload, rtcRate)
		if err != nil {
			continue
		}
		for i := range min(r.lost, maxConceal) {
			var m int
			if i == min(r.lost, maxConceal)-1 {
				m, _ = dec.DecodeFEC(r.pkt.Payload, buf[:n])
			} else {
				m, _ = dec.DecodePLC(buf[:n])
			}
			pcm = append(pcm, buf[:m]...)
		}
		m, _ := dec.Decode(r.pkt.Payload, buf)
		pcm = append(pcm, buf[:m]...)
	}
	return pcm, j.delivered, j.lost
}

// sweep：对数扫频正弦，两端 50 ms 升余弦淡入淡出，前面垫 200 ms 静音。
func sweep(dur, f0, f1, amp float64) []int16 {
	pad := rtcRate / 5
	n := int(dur * rtcRate)
	out := make([]int16, pad+n)
	k := math.Log(f1 / f0)
	fade := rtcRate / 20
	for i := range n {
		tt := float64(i) / rtcRate
		phase := 2 * math.Pi * f0 * dur / k * (math.Exp(tt/dur*k) - 1)
		g := 1.0
		if i < fade {
			g = 0.5 - 0.5*math.Cos(math.Pi*float64(i)/float64(fade))
		} else if i > n-fade {
			g = 0.5 - 0.5*math.Cos(math.Pi*float64(n-i)/float64(fade))
		}
		out[pad+i] = int16(amp * g * math.Sin(phase))
	}
	return out
}

// align 找 got 相对 ref 的延迟（样本）：先在 4 倍抽取后粗搜，再在全速率上细搜。
func align(ref, got []int16, maxLag int) int {
	seg := ref[rtcRate/2 : rtcRate/2+rtcRate] // 用 1 秒参考段
	corr := func(lag, step int) float64 {
		var s float64
		for i := 0; i < len(seg); i += step {
			j := rtcRate/2 + i + lag
			if j >= len(got) {
				break
			}
			s += float64(seg[i]) * float64(got[j])
		}
		return s
	}
	best, bestV := 0, math.Inf(-1)
	for lag := 0; lag < maxLag; lag += 4 {
		if v := corr(lag, 4); v > bestV {
			best, bestV = lag, v
		}
	}
	coarse := best
	bestV = math.Inf(-1)
	for lag := max(0, coarse-8); lag <= coarse+8; lag++ {
		if v := corr(lag, 1); v > bestV {
			best, bestV = lag, v
		}
	}
	return best
}

// segScore 是一个分析窗的结果。
type segScore struct {
	at, lag    int // 窗起点、该窗的最佳延迟（样本）
	rho, snrDB float64
}

// segments 按 250 ms 一窗，在全局延迟 ±5 ms 内各自对齐，返回每窗的相关系数和（最优增益下的）信噪比。
//
// 为什么分窗：Opus 的 VoIP 模式带高通滤波（SILK 也有相位处理），群延迟随频率变化——
// 扫频从 100 Hz 走到 6 kHz，延迟漂移约 60 个样本，用一个全局延迟去对 6 kHz 的正弦会差出好几个周期。
// 分窗对齐吸收这种色散，而采样率错误（延迟线性漂移、变调）、掉帧或插帧（延迟跳变）仍然会暴露出来。
func segments(ref, got []int16, global int) []segScore {
	const win, search = rtcRate / 4, rtcRate / 200
	var out []segScore
	for at := rtcRate/5 + win; at+win <= len(ref)-rtcRate/20; at += win { // 跳过开头淡入和结尾淡出
		x := ref[at : at+win]
		best, bestV := 0, math.Inf(-1)
		for lag := global - search; lag <= global+search; lag++ {
			if at+lag < 0 || at+lag+win > len(got) {
				continue
			}
			var s float64
			for i, v := range x {
				s += float64(v) * float64(got[at+lag+i])
			}
			if s > bestV {
				best, bestV = lag, s
			}
		}
		if at+best+win > len(got) || at+best < 0 {
			break
		}
		var xy, xx, yy float64
		for i, v := range x {
			a, b := float64(v), float64(got[at+best+i])
			xy += a * b
			xx += a * a
			yy += b * b
		}
		rho := xy / math.Sqrt(xx*yy)
		out = append(out, segScore{at: at, lag: best, rho: rho, snrDB: 10 * math.Log10(rho*rho/(1-rho*rho))})
	}
	return out
}

// 正弦扫频经 客户端编码 → 网关解码 → 重采样到模型采样率 → echo → 重采样回 48k → 网关编码 → 客户端解码，
// 和原始信号逐样本对比。两次有损 Opus 编码（VoIP 模式，各 48 kb/s）串联，所以 SNR 是感知编码的水平，
// 不是重采样的水平（重采样本身 >84 dB，见 media/resample）。重采样或帧拼接若有错，相关性和延迟稳定性会直接崩掉。
func TestAudioRoundTripThroughEcho(t *testing.T) {
	if !opus.Available {
		t.Skip("本构建没有 libopus")
	}
	local := func(se *webrtc.SettingEngine) {
		se.SetIncludeLoopbackCandidate(true)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	}
	eng := testEngine(t)
	url := startGateway(t, eng, Config{settings: local})
	ref := sweep(4, 100, 6000, 12000)

	for _, prof := range []string{"echo", "echo16k", "echo24k", "echo44k"} {
		t.Run(prof, func(t *testing.T) {
			p, code, msg := dial(t, url, prof, Config{settings: local}, true)
			if p == nil {
				t.Fatalf("offer 被拒 %d: %s", code, msg)
			}
			p.send(t, ref)
			time.Sleep(500 * time.Millisecond) // 等尾巴回来
			got, delivered, lost := p.received(t)
			global := align(ref, got, rtcRate/2)
			segs := segments(ref, got, global)
			if len(segs) < 10 {
				t.Fatalf("可分析的窗太少：%d（收到 %d 个样本）", len(segs), len(got))
			}
			rhos := make([]float64, len(segs))
			minRho, minLag, maxLag := 1.0, segs[0].lag, segs[0].lag
			for i, s := range segs {
				rhos[i] = s.rho
				minRho = min(minRho, s.rho)
				minLag, maxLag = min(minLag, s.lag), max(maxLag, s.lag)
			}
			slices.Sort(rhos)
			med := rhos[len(rhos)/2]
			t.Logf("%-8s 收到 %d 包（丢 %d），样本数 %d/%d；延迟 %.1f–%.1f ms；%d 个 250ms 窗：ρ 中位数 %.4f（SNR %.1f dB），最差 %.4f（SNR %.1f dB）",
				prof, delivered, lost, len(got), len(ref), float64(minLag)*1000/rtcRate, float64(maxLag)*1000/rtcRate,
				len(segs), med, 10*math.Log10(med*med/(1-med*med)), minRho, 10*math.Log10(minRho*minRho/(1-minRho*minRho)))
			if d := len(got) - len(ref); d < -frameSamples || d > frameSamples {
				t.Errorf("样本数对不上：收到 %d，送出 %d（掉帧/插帧或采样率不对）", len(got), len(ref))
			}
			if maxLag-minLag > rtcRate/500 { // 2 ms：编码器相位色散约 1.3 ms，采样率差 0.1% 在 4 秒里就漂 4 ms
				t.Errorf("延迟漂移 %d 个样本，超过 2 ms", maxLag-minLag)
			}
			if med < 0.97 || minRho < 0.9 {
				t.Errorf("往返信号失真过大：ρ 中位数 %.4f，最差 %.4f", med, minRho)
			}
		})
	}
}

// lossyNet 搭一个 Pion 虚拟网络：网关 10.0.0.1、客户端 10.0.0.2，路由器上按 loss 概率随机丢 RTP 包
// （STUN/DTLS/RTCP 都放行，重传的 RTP 包同样会被随机丢）。
type lossyNet struct {
	gw, cl func(*webrtc.SettingEngine)
	armed  atomic.Bool

	mu        sync.Mutex
	rng       *rand.Rand
	sent      map[string]map[uint16]int // 源地址 → 序号 → 出现次数
	dropped   map[string]int
	nacks     map[string]int
	retrans   map[string]int
	loss      float64
	gwAddr    string
	routerRef *vnet.Router
}

func newLossyNet(t *testing.T, loss float64) *lossyNet {
	t.Helper()
	lf := logging.NewDefaultLoggerFactory()
	lf.DefaultLogLevel = logging.LogLevelError
	r, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "10.0.0.0/24", LoggerFactory: lf})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(ip string) *vnet.Net {
		n, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{ip}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.AddNet(n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	gwNet, clNet := mk("10.0.0.1"), mk("10.0.0.2")
	ln := &lossyNet{
		rng: rand.New(rand.NewPCG(1, 2)), loss: loss, gwAddr: "10.0.0.1",
		sent: map[string]map[uint16]int{}, dropped: map[string]int{}, nacks: map[string]int{}, retrans: map[string]int{},
		routerRef: r,
	}
	r.AddChunkFilter(ln.filter)
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	settings := func(n *vnet.Net) func(*webrtc.SettingEngine) {
		return func(se *webrtc.SettingEngine) {
			se.SetNet(n)
			se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
			se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		}
	}
	ln.gw, ln.cl = settings(gwNet), settings(clNet)
	return ln
}

func (ln *lossyNet) dir(c vnet.Chunk) string {
	if c.SourceAddr().String()[:len(ln.gwAddr)] == ln.gwAddr {
		return "网关→客户端"
	}
	return "客户端→网关"
}

func (ln *lossyNet) filter(c vnet.Chunk) bool {
	b := c.UserData()
	if len(b) < 12 || b[0]>>6 != 2 {
		return true // STUN / DTLS
	}
	ln.mu.Lock()
	defer ln.mu.Unlock()
	d := ln.dir(c)
	if b[1] >= 192 && b[1] <= 223 { // RTCP（SRTCP 头是明文）
		if b[1] == 205 && b[0]&0x1f == 1 { // RTPFB / Generic NACK
			ln.nacks[d]++
		}
		return true
	}
	if !ln.armed.Load() {
		return true
	}
	seq := uint16(b[2])<<8 | uint16(b[3])
	if ln.sent[d] == nil {
		ln.sent[d] = map[uint16]int{}
	}
	if ln.sent[d][seq]++; ln.sent[d][seq] > 1 {
		ln.retrans[d]++
	}
	if ln.rng.Float64() < ln.loss {
		ln.dropped[d]++
		return false
	}
	return true
}

type lossResult struct {
	gwIn, clIn      float64 // 两个方向的帧完整率
	gwStats         audioInStats
	clDeliv, clLost uint64
	nacks, retrans  map[string]int
	dropped         map[string]int
}

func runLossy(t *testing.T, loss float64, disableNACK bool) lossResult {
	ln := newLossyNet(t, loss)
	eng := testEngine(t)
	stats := make(chan audioInStats, 1)
	url := startGateway(t, eng, Config{DisableNACK: disableNACK, settings: ln.gw, onAudioIn: func(s audioInStats) { stats <- s }})
	p, code, msg := dial(t, url, "echo", Config{DisableNACK: disableNACK, settings: ln.cl}, true)
	if p == nil {
		t.Fatalf("offer 被拒 %d: %s", code, msg)
	}
	ln.armed.Store(true)
	p.send(t, sweep(5, 200, 4000, 10000))
	time.Sleep(600 * time.Millisecond) // 让最后的重传和回声到齐
	ln.armed.Store(false)
	_, deliv, lost := p.received(t)
	_ = p.pc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = eng.Shutdown(ctx) // 结束会话，网关的输入协程交出统计
	var gs audioInStats
	select {
	case gs = <-stats:
	case <-time.After(5 * time.Second):
		t.Fatal("没拿到网关输入统计")
	}
	ln.mu.Lock()
	defer ln.mu.Unlock()
	return lossResult{
		gwIn:    float64(gs.Delivered) / float64(gs.Delivered+gs.Lost),
		clIn:    float64(deliv) / float64(deliv+lost),
		gwStats: gs, clDeliv: deliv, clLost: lost,
		nacks: maps(ln.nacks), retrans: maps(ln.retrans), dropped: maps(ln.dropped),
	}
}

func maps(m map[string]int) map[string]int {
	c := make(map[string]int, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

// 两个方向各 10% 随机丢 RTP：开 NACK 时重传把缺口补回来，帧完整率显著高于不开。
func TestNACKRecoversLoss(t *testing.T) {
	if !opus.Available {
		t.Skip("本构建没有 libopus")
	}
	const loss = 0.10
	var with, without lossResult
	t.Run("nack", func(t *testing.T) { with = runLossy(t, loss, false) })
	t.Run("no-nack", func(t *testing.T) { without = runLossy(t, loss, true) })
	for _, c := range []struct {
		name string
		r    lossResult
	}{{"开 NACK", with}, {"关 NACK", without}} {
		t.Logf("%s：客户端→网关 完整率 %.1f%%（交付 %d，判丢 %d，补洞 %d，隐藏 %d 帧）；网关→客户端 完整率 %.1f%%（交付 %d，判丢 %d）",
			c.name, 100*c.r.gwIn, c.r.gwStats.Delivered, c.r.gwStats.Lost, c.r.gwStats.Filled, c.r.gwStats.Concealed,
			100*c.r.clIn, c.r.clDeliv, c.r.clLost)
		t.Logf("%s：路由器丢弃 %v，NACK 包 %v，重传 RTP %v", c.name, c.r.dropped, c.r.nacks, c.r.retrans)
	}
	if with.gwIn < 0.98 || with.clIn < 0.98 {
		t.Errorf("开 NACK 后完整率应 ≥ 98%%：客户端→网关 %.1f%%，网关→客户端 %.1f%%", 100*with.gwIn, 100*with.clIn)
	}
	if without.gwIn > 0.95 || without.clIn > 0.95 {
		t.Errorf("不开 NACK 时 10%% 丢包下完整率应明显低于 100%%：%.1f%% / %.1f%%（丢包注入没生效？）", 100*without.gwIn, 100*without.clIn)
	}
	for _, d := range []string{"客户端→网关", "网关→客户端"} {
		if with.nacks[d] == 0 || with.retrans[d] == 0 {
			t.Errorf("%s 没有观察到 NACK/重传：nack=%v retrans=%v", d, with.nacks, with.retrans)
		}
		if without.retrans[d] != 0 {
			t.Errorf("关 NACK 时 %s 不该有重传，得到 %d", d, without.retrans[d])
		}
	}
}

// 没有 libopus 的构建：带音频的 offer 明确回 501，只有 DataChannel 的连接照常工作。
func TestAudioUnavailableIsExplicit(t *testing.T) {
	if opus.Available {
		t.Skip("本构建带 libopus")
	}
	eng := testEngine(t)
	url := startGateway(t, eng, Config{})
	p, code, msg := dial(t, url, "echo", Config{}, true)
	if p != nil || code != http.StatusNotImplemented {
		t.Fatalf("应回 501，得到 %d %q", code, msg)
	}
	t.Logf("501: %s", msg)
}

// DataChannel 文本回环（两种构建都跑）。
func TestDataChannelEcho(t *testing.T) {
	eng := testEngine(t)
	url := startGateway(t, eng, Config{})
	p, code, msg := dial(t, url, "echo", Config{}, false)
	if p == nil {
		t.Fatalf("offer 被拒 %d: %s", code, msg)
	}
	if err := p.dc.SendText(`{"kind":"text","codec":"text","text":"你好"}`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		for _, m := range p.msgs {
			if bytes.Contains([]byte(m), []byte("你好")) {
				p.mu.Unlock()
				return
			}
		}
		p.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("没收到回声，收到 %v", p.msgs)
}

func TestICEConfigValidated(t *testing.T) {
	eng := testEngine(t)
	if _, err := New(gateway.HeaderResolver(eng, "local"), Config{ICEServers: []ICEServer{{URLs: []string{"turn:turn.example.org:3478"}}}}); err == nil {
		t.Error("TURN 缺凭据应在启动时报错")
	}
	if _, err := New(gateway.HeaderResolver(eng, "local"), Config{ICEServers: []ICEServer{{URLs: []string{"stun:stun.example.org:3478"}}}}); err != nil {
		t.Errorf("STUN 配置应通过：%v", err)
	}
	if _, err := New(gateway.HeaderResolver(eng, "local"), Config{ICEServers: []ICEServer{{URLs: []string{"turn:turn.example.org:3478"}, Username: "u", Credential: "p"}}}); err != nil {
		t.Errorf("带凭据的 TURN 配置应通过：%v", err)
	}
}
