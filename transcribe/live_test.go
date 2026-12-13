package transcribe

// 真测（默认跳过）：经 transcribe.WAV 调百炼 qwen-audio-3.1-asr-flash 识别一段真人声。
// 会调真模型、花一点额度，只在明确要求时跑：
//
//	VOX_LIVE_DASHSCOPE=1 DASHSCOPE_API_KEY=… VOX_LIVE_WAV=录音.wav VOX_LIVE_EXPECT=欢迎 go test ./transcribe -run TestLiveWAV -v
//
// VOX_LIVE_WAV 是 16 kHz 单声道 16 位 PCM 的 WAV（如 ffmpeg -i in.ogg -ac 1 -ar 16000 -c:a pcm_s16le out.wav）；
// VOX_LIVE_EXPECT 是结果里应出现的词，不给只打印结果。VOX_LIVE_LANG 给语种提示（可省）。

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/engine"
)

func TestLiveWAV(t *testing.T) {
	if os.Getenv("VOX_LIVE_DASHSCOPE") != "1" || os.Getenv("DASHSCOPE_API_KEY") == "" || os.Getenv("VOX_LIVE_WAV") == "" {
		t.Skip("真测：设置 VOX_LIVE_DASHSCOPE=1、DASHSCOPE_API_KEY 和 VOX_LIVE_WAV 才跑（会调真模型、花额度）")
	}
	wav, err := os.ReadFile(os.Getenv("VOX_LIVE_WAV"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]string{"model": "qwen-audio-3.1-asr-flash", "endpoint": "auto"})
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "live", Profiles: map[string]engine.Profile{"asr": {Driver: "dashscope", Config: cfg}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := WAV(ctx, ten, "asr", wav, Options{Language: os.Getenv("VOX_LIVE_LANG")})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("text %q usage %+v (reported %v)", res.Text, res.Usage, res.UsageReported)
	if want := os.Getenv("VOX_LIVE_EXPECT"); want != "" && !strings.Contains(res.Text, want) {
		t.Errorf("识别结果里没有 %q：%q", want, res.Text)
	}
}
