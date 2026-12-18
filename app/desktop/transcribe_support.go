package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/transcribe"
)

// explainTranscribeError 把识别错误换成用户能照着处理的话。
// 宿主模型能力和旧核心语音输入共用，不依赖旧核心状态。
func explainTranscribeError(err error) string {
	var ue *contract.UpstreamError
	var netErr net.Error
	switch {
	case errors.Is(err, transcribe.ErrUnfinished):
		return "服务商结束了会话，还有文字没有定稿"
	case errors.Is(err, transcribe.ErrTurn):
		return "服务商报告单句识别失败，未自动重试（" + err.Error() + "）"
	case errors.Is(err, context.DeadlineExceeded):
		return "等了 2 分钟没有结果，请检查网络，或换一个模型"
	case errors.Is(err, engine.ErrUnknownProfile):
		return "模型已经不可用（渠道配置改过了），请重新选择"
	case errors.As(err, &ue):
		detail := strings.TrimSpace(ue.Code + " " + ue.Message)
		switch ue.Class {
		case contract.UpstreamAuth:
			return "服务商不认这把密钥，请更换渠道密钥（" + detail + "）"
		case contract.UpstreamPermission:
			return "账号没有权限或欠费，请到服务商控制台处理（" + detail + "）"
		case contract.UpstreamNotFound:
			return "服务商那里没有这个模型，请检查模型名（" + detail + "）"
		case contract.UpstreamRateLimit:
			return "被服务商限流或额度用完，稍后再试（" + detail + "）"
		case contract.UpstreamBadRequest:
			return "服务商不接受这次请求（" + detail + "）"
		}
		return "服务商出错：" + ue.Error()
	case errors.As(err, &netErr):
		return "连不上识别服务（检查网络和渠道地址）：" + err.Error()
	}
	return err.Error()
}

// wavFile 给 16 位单声道 PCM 加 WAV 头。
func wavFile(pcm []byte, rate int) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}
