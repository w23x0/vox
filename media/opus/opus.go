// Package opus 是 libopus 的薄封装：PCM16 ⇄ Opus，供网关在边界上转码。
//
// 内核内部一律用 PCM16（contract.CodecPCM16），只有对接 WebRTC 这类外部协议时才需要 Opus，
// 所以 cgo 依赖被关在这个小包里，内核其他包都不依赖它。
//
// 构建条件：cgo 打开且系统有 libopus 开发包（Debian/Ubuntu: libopus-dev，Fedora: opus-devel，
// Arch: opus）时用真实实现；CGO_ENABLED=0 或加 -tags noopus 时编进一个桩，
// Available 为 false，所有构造函数返回 ErrUnavailable。
//
// Encoder / Decoder 都不是并发安全的：一路流一个实例，由一个 goroutine 使用。
package opus

import "errors"

// ErrUnavailable：本次构建没有编进 libopus。
var ErrUnavailable = errors.New("opus: 此构建未启用 libopus（需要 cgo + libopus 开发包，且不带 noopus 标签）")

// Application 是编码器的用途预设，对应 OPUS_APPLICATION_*。
type Application int

const (
	// AppVoIP：语音优先（WebRTC 的常规选择），支持带内 FEC。
	AppVoIP Application = 2048
	// AppAudio：音乐/高保真，CELT 为主。
	AppAudio Application = 2049
	// AppLowDelay：只用 CELT，算法延迟最低。
	AppLowDelay Application = 2051
)

// 合法采样率：libopus 只接受这几种，其他采样率要先重采样（见 media/resample）。
var rates = [...]int{8000, 12000, 16000, 24000, 48000}

// ValidRate 报告 rate 是否是 libopus 支持的采样率。
func ValidRate(rate int) bool {
	for _, r := range rates {
		if r == rate {
			return true
		}
	}
	return false
}

// MaxPacket 是一个 Opus 包的推荐缓冲上限（RFC 6716 建议 1275 字节 × 3 帧以内，这里留余量）。
const MaxPacket = 4000
