package transcribe

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
)

const asrPath = "/api/v1/services/aigc/multimodal-generation/generation"

// wavOf 给单声道 16 位 PCM 加 WAV 头；extra 是插在 fmt 和 data 之间的块（测跳过 LIST）。
func wavOf(pcm []byte, rate, channels, bits int, extra []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(extra)+len(pcm)))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(channels))
	binary.Write(&b, binary.LittleEndian, uint32(rate))
	binary.Write(&b, binary.LittleEndian, uint32(rate*channels*bits/8))
	binary.Write(&b, binary.LittleEndian, uint16(channels*bits/8))
	binary.Write(&b, binary.LittleEndian, uint16(bits))
	b.Write(extra)
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

// pattern 是一段每个字节都不一样（按位置）的 PCM：服务端收到的和它逐字节相同，才说明没丢帧、没乱序、没重复。
func pattern(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte(i*7 + i/251)
	}
	return p
}

// fakeServer 是本地假的百炼原生识别接口。handle 拿到解出来的请求体和其中音频的 WAV 字节。
func fakeServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body map[string]any, wav []byte)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != asrPath || r.Header.Get("X-DashScope-SSE") != "disable" || r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		var wav []byte
		if msgs, _ := dig(body, "input", "messages").([]any); len(msgs) == 1 {
			s, _ := dig(msgs[0], "content", 0, "input_audio", "data").(string)
			if b64, ok := strings.CutPrefix(s, "data:audio/wav;base64,"); ok {
				wav, _ = base64.StdEncoding.DecodeString(b64)
			}
		}
		handle(w, r, body, wav)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

// tenant 开一个租户，profile "asr" 是指向假服务的 qwen-audio-3.1-asr-flash。
func tenant(t *testing.T, endpoint string) *engine.Tenant {
	t.Helper()
	cfg, _ := json.Marshal(map[string]string{"model": "qwen-audio-3.1-asr-flash", "endpoint": endpoint, "api_key": "sk-test"})
	eng := engine.New(nil)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"asr":  {Driver: "dashscope", Config: cfg},
		"echo": {Driver: "echo"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return ten
}

// 正常路径：录音原样到上游（格式、采样率、语种提示按文档），全文、用量原样回来，会话收干净。
func TestWAV(t *testing.T) {
	pcm := pattern(16000 * 2 * 73 / 10) // 7.3 秒：多于 maxFrames 个 100 ms，帧会切大
	var calls atomic.Int32
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
		calls.Add(1)
		if dig(b, "model") != "qwen-audio-3.1-asr-flash" || dig(b, "parameters", "format") != "wav" || dig(b, "parameters", "sample_rate") != "16000" {
			t.Errorf("body %v", b)
		}
		if lang := dig(b, "parameters", "language_hints", 0); lang != "zh" {
			t.Errorf("language_hints %v", lang)
		}
		got, err := PCMFromWAV(wav, 16000)
		if err != nil || !bytes.Equal(got, pcm) {
			t.Errorf("上游收到的音频和录音不一样：%d / %d 字节，%v", len(got), len(pcm), err)
		}
		// 千问平台 Qwen-Audio-ASR HTTP API 文档的响应形状（output.text + usage）
		io.WriteString(w, `{"output":{"text":"欢迎使用阿里云。"},"usage":{"input_tokens":78,"output_tokens":9,"duration":7},"request_id":"r"}`)
	})
	ten := tenant(t, srv.URL)
	res, err := WAV(context.Background(), ten, "asr", wavOf(pcm, 16000, 1, 16, []byte("LIST\x03\x00\x00\x00abc\x00")), Options{Language: "zh"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "欢迎使用阿里云。" || !res.UsageReported || res.Usage.InputTokens != 78 || res.Usage.InputAudioSeconds != 7 {
		t.Fatalf("%+v", res)
	}
	if calls.Load() != 1 {
		t.Fatalf("上游被调了 %d 次", calls.Load())
	}
	if n := len(ten.Sessions()); n != 0 {
		t.Fatalf("还剩 %d 个会话", n)
	}
}

// 不给语种时不带 language_hints（自动识别）；"auto" 同空。
func TestWAVAutoLanguage(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
		if dig(b, "parameters", "language_hints") != nil {
			t.Errorf("自动识别不该带 language_hints：%v", b)
		}
		io.WriteString(w, `{"output":{"text":"hi"},"request_id":"r"}`)
	})
	ten := tenant(t, srv.URL)
	for _, lang := range []string{"", "auto"} {
		res, err := WAV(context.Background(), ten, "asr", wavOf(pattern(3200), 16000, 1, 16, nil), Options{Language: lang})
		if err != nil || res.Text != "hi" || res.UsageReported {
			t.Fatalf("%q: %+v %v", lang, res, err)
		}
	}
}

// 本地能查出来的错误不发请求，直接报 ErrBadInput。
func TestWAVBadInput(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
		t.Error("不该发请求")
	})
	ten := tenant(t, srv.URL)
	ok := wavOf(pattern(3200), 16000, 1, 16, nil)
	for name, c := range map[string]struct {
		profile string
		wav     []byte
		lang    string
		format  bool // 应是 ErrFormat
	}{
		"8 kHz":   {"asr", wavOf(pattern(3200), 8000, 1, 16, nil), "", true},
		"双声道":     {"asr", wavOf(pattern(3200), 16000, 2, 16, nil), "", true},
		"8 位":     {"asr", wavOf(pattern(3200), 16000, 1, 8, nil), "", true},
		"不是 WAV":  {"asr", []byte("OggS…"), "", true},
		"截断":      {"asr", ok[:len(ok)-10], "", true},
		"没有 data": {"asr", ok[:36], "", true},
		"空录音":     {"asr", wavOf(nil, 16000, 1, 16, nil), "", false},
		"不支持的语种":  {"asr", ok, "xx", false},
		"不能识别的模型": {"echo", ok, "", false},
		"没有这个模型":  {"nope", ok, "", false},
	} {
		_, err := WAV(context.Background(), ten, c.profile, c.wav, Options{Language: c.lang})
		switch {
		case err == nil:
			t.Errorf("%s：应报错", name)
		case c.format && !errors.Is(err, ErrFormat):
			t.Errorf("%s：应是 ErrFormat：%v", name, err)
		case c.profile == "nope" && !errors.Is(err, engine.ErrUnknownProfile):
			t.Errorf("%s：%v", name, err)
		case c.profile != "nope" && !errors.Is(err, contract.ErrBadInput):
			t.Errorf("%s：应是 ErrBadInput：%v", name, err)
		}
	}
}

// 上游报错：HTTP 错误码和「200 里装着错误」都原样带出厂商错误码（contract.UpstreamError）。
func TestWAVUpstreamError(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		class  contract.ErrorClass
	}{
		"欠费":      {400, `{"code":"Arrearage","message":"Access denied, please make sure your account is in good standing.","request_id":"r"}`, contract.UpstreamPermission},
		"密钥不对":    {401, `{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"r"}`, contract.UpstreamAuth},
		"200 带错误": {200, `{"code":"InvalidParameter","message":"The audio is too long.","request_id":"r"}`, contract.UpstreamBadRequest},
	} {
		srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		})
		ten := tenant(t, srv.URL)
		_, err := WAV(context.Background(), ten, "asr", wavOf(pattern(3200), 16000, 1, 16, nil), Options{})
		var ue *contract.UpstreamError
		if !errors.As(err, &ue) || ue.Class != c.class {
			t.Errorf("%s：%v", name, err)
		}
		if n := len(ten.Sessions()); n != 0 {
			t.Errorf("%s：还剩 %d 个会话", name, n)
		}
	}
}

// 取消：上游一直不回，调用方取消后立刻返回 ctx 的错误，上游请求也被断开，会话收干净。
func TestWAVCancel(t *testing.T) {
	arrived, closed := make(chan struct{}), make(chan struct{})
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
		close(arrived)
		<-r.Context().Done()
		close(closed)
	})
	ten := tenant(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := WAV(ctx, ten, "asr", wavOf(pattern(32000), 16000, 1, 16, nil), Options{})
		errc <- err
	}()
	<-arrived
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回 context.Canceled：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后没有返回")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("上游请求没有被断开")
	}
	if n := len(ten.Sessions()); n != 0 {
		t.Fatalf("还剩 %d 个会话", n)
	}
}

// 超时同理：调用方的 deadline 到了就返回，不挂起。
func TestWAVDeadline(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any, wav []byte) {
		<-r.Context().Done()
	})
	ten := tenant(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := WAV(ctx, ten, "asr", wavOf(pattern(3200), 16000, 1, 16, nil), Options{})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

func TestPCMFromWAVOddChunk(t *testing.T) {
	// 奇数长度的块后面有一个填充字节，跳过它才能找到 data。
	wav := wavOf(pattern(4), 16000, 1, 16, []byte("junk\x01\x00\x00\x00z\x00"))
	got, err := PCMFromWAV(wav, 16000)
	if err != nil || !bytes.Equal(got, pattern(4)) {
		t.Fatalf("%v %v", got, err)
	}
}

// fakeASR 是测试用的识别 driver：按 out 原样吐帧，用来测输出怎么拼。
type fakeASR struct{ out []contract.Frame }

func (d fakeASR) Open(json.RawMessage) (contract.Model, error) { return d, nil }

func (d fakeASR) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary}, Transcribe: &contract.Transcribe{AutoLanguage: true},
		AudioIn: &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}}
}

func (d fakeASR) Run(ctx context.Context, c contract.Call) error {
	for range c.In { // 读完输入
	}
	for _, f := range d.out {
		if err := c.Out.Put(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

func caption(text string, final bool) contract.Frame {
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionSource, ID: "s1", Text: text, Final: final})
	return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
}

func init() {
	contract.Register("test-both", fakeASR{out: []contract.Frame{caption("你", false), caption("你好。", true), contract.Text("你好。"), contract.EndTurn(contract.TurnStop)}})
	contract.Register("test-captions", fakeASR{out: []contract.Frame{caption("你", false), caption("你好。", true), caption("再见。", true), contract.EndTurn(contract.TurnStop)}})
	contract.Register("test-deltas", fakeASR{out: []contract.Frame{contract.Text("你好，"), contract.Text("再见。"), contract.EndTurn(contract.TurnStop)}})
	contract.Register("test-turnerr", fakeASR{out: []contract.Frame{contract.TurnEnd{Reason: contract.TurnError, Code: "InternalError", Message: "boom"}.Frame()}})
	contract.Register("test-filtered", fakeASR{out: []contract.Frame{contract.Text("partial"), contract.EndTurn(contract.TurnContentFilter)}})
}

type pickSecond struct{}

func (pickSecond) Order(_ string, c []engine.Candidate) []engine.Candidate { return c[1:] }

// 路线展示的是首个候选。真正接收录音的模型可能没有相同的能力。
func TestSelectedRecognitionModel(t *testing.T) {
	eng := engine.New(nil, engine.WithSelector(pickSecond{}))
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: map[string]engine.Profile{
		"asr":   {Driver: "echo", Config: json.RawMessage(`{"asr":true}`)},
		"audio": {Driver: "echo", Config: json.RawMessage(`{"audio":{"rate":16000,"channels":1,"codec":"pcm16"}}`)},
		"wrong": {Route: &engine.RouteConfig{Candidates: []string{"asr", "audio"}}},
		"right": {Route: &engine.RouteConfig{Candidates: []string{"audio", "asr"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wav := wavOf(pattern(3200), 16000, 1, 16, nil)
	if _, err := WAV(t.Context(), ten, "wrong", wav, Options{}); !errors.Is(err, contract.ErrBadInput) {
		t.Errorf("accepted a non-recognition candidate: %v", err)
	}
	if _, err := WAV(t.Context(), ten, "right", wav, Options{}); err != nil {
		t.Errorf("refused selected recognition model: %v", err)
	}
	live, err := Stream(t.Context(), ten, "right", StreamOptions{})
	if err != nil {
		t.Fatalf("refused selected streaming model: %v", err)
	}
	live.Cancel()
}

// 输出怎么拼：字幕和全文都发时只取全文（不拼两遍）；只发字幕时拼定稿句；纯文本分几帧按顺序拼；turn_end 报错就报错。
func TestOutputAssembly(t *testing.T) {
	eng := engine.New(nil)
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "x", Profiles: map[string]engine.Profile{
		"both": {Driver: "test-both"}, "captions": {Driver: "test-captions"}, "deltas": {Driver: "test-deltas"}, "turnerr": {Driver: "test-turnerr"},
		"filtered": {Driver: "test-filtered"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wav := wavOf(pattern(3200), 16000, 1, 16, nil)
	for profile, want := range map[string]string{"both": "你好。", "captions": "你好。再见。", "deltas": "你好，再见。"} {
		res, err := WAV(context.Background(), ten, profile, wav, Options{})
		if err != nil || res.Text != want {
			t.Errorf("%s：%q %v", profile, res.Text, err)
		}
	}
	if _, err := WAV(context.Background(), ten, "turnerr", wav, Options{}); !errors.Is(err, ErrTurn) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("turn_end 报错应返回错误：%v", err)
	}
	if res, err := WAV(t.Context(), ten, "filtered", wav, Options{}); !errors.Is(err, ErrTurn) || res.Text != "" {
		t.Errorf("filtered output: %q, %v", res.Text, err)
	}
}
