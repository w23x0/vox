package dashscope

// 真测（默认跳过）：driver 直接调百炼 qwen-audio-3.1-asr-flash 识别一段真人声，打印所有输出帧（含带说话人的字幕）。
// 会调真模型、花一点额度，只在明确要求时跑：
//
//	VOX_LIVE_DASHSCOPE=1 DASHSCOPE_API_KEY=… VOX_LIVE_PARAMS='{"diarize":true}' go test ./drivers/dashscope -run TestLiveQwenAudioASR -v
//
// 音频同 gateway/compatgw/live_dashscope_test.go：app/recordings/samples/game-night.speak.ogg 第 5.3–7.5 秒，ffmpeg 解成 16 kHz。

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/wsfake"
)

func TestLiveQwenAudioASR(t *testing.T) {
	if os.Getenv("VOX_LIVE_DASHSCOPE") != "1" || os.Getenv("DASHSCOPE_API_KEY") == "" {
		t.Skip("真测：设置 VOX_LIVE_DASHSCOPE=1 和 DASHSCOPE_API_KEY 才跑（会调真模型、花额度）")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("没有 ffmpeg，解不了样例音频")
	}
	pcm, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", "5.3", "-t", "2.2",
		"-i", "../../app/recordings/samples/game-night.speak.ogg", "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil || len(pcm) == 0 {
		t.Fatalf("ffmpeg: %v", err)
	}
	m, err := Driver{}.Open(json.RawMessage(`{"model":"qwen-audio-3.1-asr-flash","endpoint":"auto"}`))
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan contract.Frame, len(pcm)/3200+1)
	for off := 0; off < len(pcm); off += 3200 {
		in <- contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm[off:min(off+3200, len(pcm))]}
	}
	close(in)
	sink := wsfake.NewSink()
	call := contract.Call{Mode: contract.Unary, In: in, Out: sink, Report: func(u contract.Usage) { t.Logf("usage %+v", u) }}
	if p := os.Getenv("VOX_LIVE_PARAMS"); p != "" {
		call.Params = json.RawMessage(p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := m.Run(ctx, call); err != nil {
		t.Fatal(err)
	}
	var text string
	for _, f := range sink.All() {
		t.Logf("%s %s %s", f.Kind, f.Codec, f.Data)
		if f.Kind == contract.KindText && f.Codec == contract.CodecText {
			text += string(f.Data)
		}
	}
	if !strings.Contains(text, "欢迎") {
		t.Errorf("识别结果里没有「欢迎」：%q", text)
	}
}
