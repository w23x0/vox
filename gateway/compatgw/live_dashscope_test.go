package compatgw

// 真测（默认跳过）：经 /v1/realtime?intent=transcription 手动提交一段真人声，交给百炼 qwen-audio-3.1-asr-flash 识别。
// 这是真服务、真密钥、真模型，会花一点额度（约 2 秒音频，几十个 token），所以只在明确要求时跑：
//
//	VOX_LIVE_DASHSCOPE=1 DASHSCOPE_API_KEY=… go test ./gateway/compatgw -run TestLiveDashScopeTranscription -v
//
// 音频是仓库里的回放样例 app/recordings/samples/game-night.speak.ogg 第 5.3–7.5 秒（「听得到，欢迎欢迎！」），
// 用 ffmpeg 解成 24 kHz PCM16（OpenAI Realtime 的输入格式），没装 ffmpeg 就跳过。
// VOX_LIVE_PARAMS 可以给一段 JSON 当 ?params=（比如 {"vocabulary":["欢迎"]}），用来试别的参数。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
)

func TestLiveDashScopeTranscription(t *testing.T) {
	if os.Getenv("VOX_LIVE_DASHSCOPE") != "1" || os.Getenv("DASHSCOPE_API_KEY") == "" {
		t.Skip("真测：设置 VOX_LIVE_DASHSCOPE=1 和 DASHSCOPE_API_KEY 才跑（会调真模型、花额度）")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("没有 ffmpeg，解不了样例音频")
	}
	pcm, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", "5.3", "-t", "2.2",
		"-i", "../../app/recordings/samples/game-night.speak.ogg", "-ac", "1", "-ar", "24000", "-f", "s16le", "-").Output()
	if err != nil || len(pcm) == 0 {
		t.Fatalf("ffmpeg: %v", err)
	}

	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"asr": {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-audio-3.1-asr-flash","endpoint":"auto"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	s := &server{resolve: gateway.HeaderResolver(eng, "local"), rtIdle: time.Second, rtFirstWait: time.Second}
	srv := httptest.NewServer(gateway.Guard(s.mux(), gateway.GuardConfig{Token: rtTok, Deny: Deny}))
	defer srv.Close()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime?intent=transcription&model=asr"
	if p := os.Getenv("VOX_LIVE_PARAMS"); p != "" {
		u += "&params=" + url.QueryEscape(p)
	}

	cl, sess := txDial(t, u)
	if inputOf(sess)["turn_detection"] != nil {
		t.Fatalf("Unary 模型应默认手动提交：%v", sess)
	}
	for off := 0; off < len(pcm); off += 9600 {
		cl.send(appendEv(pcm[off:min(off+9600, len(pcm))]))
	}
	cl.send(`{"type":"input_audio_buffer.commit"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for {
		_, b, err := cl.c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var ev map[string]any
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s", b)
		switch ev["type"] {
		case "conversation.item.input_audio_transcription.completed":
			if tr, _ := ev["transcript"].(string); !strings.Contains(tr, "欢迎") {
				t.Errorf("识别结果里没有「欢迎」：%q", tr)
			}
			return
		case "conversation.item.input_audio_transcription.failed", "error":
			t.Fatalf("识别失败：%s", b)
		}
	}
}
