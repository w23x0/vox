//go:build cgo && !noopus

package opus

/*
#cgo pkg-config: opus
#include <opus.h>

// opus_*_ctl 是变参宏，cgo 调不了，这里各包一层定参函数。
static int vox_enc_set_bitrate(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_BITRATE(v)); }
static int vox_enc_set_fec(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_INBAND_FEC(v)); }
static int vox_enc_set_loss(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_PACKET_LOSS_PERC(v)); }
static int vox_enc_set_complexity(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_COMPLEXITY(v)); }
static int vox_enc_lookahead(OpusEncoder *e, opus_int32 *v) { return opus_encoder_ctl(e, OPUS_GET_LOOKAHEAD(v)); }
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// Available 报告本次构建能否编解码 Opus。
const Available = true

// Version 返回 libopus 的版本串。
func Version() string { return C.GoString(C.opus_get_version_string()) }

func opusErr(op string, code C.int) error {
	return fmt.Errorf("opus: %s: %s", op, C.GoString(C.opus_strerror(code)))
}

// Encoder 把 PCM16 编成 Opus 包。
type Encoder struct {
	st       *C.OpusEncoder
	channels int
	cleanup  runtime.Cleanup
}

// NewEncoder 创建编码器。rate 必须是 ValidRate 接受的值，channels 为 1 或 2。
func NewEncoder(rate, channels int, app Application) (*Encoder, error) {
	if !ValidRate(rate) || channels < 1 || channels > 2 {
		return nil, fmt.Errorf("opus: 不支持的格式 %d Hz × %d 声道", rate, channels)
	}
	var code C.int
	st := C.opus_encoder_create(C.opus_int32(rate), C.int(channels), C.int(app), &code)
	if code != C.OPUS_OK {
		return nil, opusErr("encoder_create", code)
	}
	e := &Encoder{st: st, channels: channels}
	// 忘了 Close 也不泄漏 C 内存；Close 时取消这个兜底。
	e.cleanup = runtime.AddCleanup(e, func(p *C.OpusEncoder) { C.opus_encoder_destroy(p) }, st)
	return e, nil
}

// Encode 编码一帧。pcm 是交织的样本，每声道样本数必须是合法帧长（2.5/5/10/20/40/60 ms）。
// 返回写入 out 的字节数；out 建议至少 MaxPacket 字节。
func (e *Encoder) Encode(pcm []int16, out []byte) (int, error) {
	if e.st == nil {
		return 0, errors.New("opus: encoder closed")
	}
	if len(pcm) == 0 || len(pcm)%e.channels != 0 || len(out) == 0 {
		return 0, errors.New("opus: encode: 输入或输出缓冲为空")
	}
	n := C.opus_encode(e.st, (*C.opus_int16)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)/e.channels),
		(*C.uchar)(unsafe.Pointer(&out[0])), C.opus_int32(len(out)))
	if n < 0 {
		return 0, opusErr("encode", n)
	}
	return int(n), nil
}

func (e *Encoder) ctl(op string, code C.int) error {
	if code != C.OPUS_OK {
		return opusErr(op, code)
	}
	return nil
}

// SetBitrate 设置目标码率（bit/s）。
func (e *Encoder) SetBitrate(bps int) error {
	return e.ctl("set_bitrate", C.vox_enc_set_bitrate(e.st, C.opus_int32(bps)))
}

// SetInbandFEC 打开/关闭带内 FEC（只在 SILK/混合模式下生效，即 AppVoIP 的常规码率）。
func (e *Encoder) SetInbandFEC(on bool) error {
	v := 0
	if on {
		v = 1
	}
	return e.ctl("set_inband_fec", C.vox_enc_set_fec(e.st, C.opus_int32(v)))
}

// SetPacketLossPerc 告诉编码器预期丢包率（0–100），它据此决定 FEC 的冗余量。
func (e *Encoder) SetPacketLossPerc(p int) error {
	return e.ctl("set_packet_loss_perc", C.vox_enc_set_loss(e.st, C.opus_int32(p)))
}

// SetComplexity 设置计算复杂度（0–10，默认 9 或 10）。
func (e *Encoder) SetComplexity(c int) error {
	return e.ctl("set_complexity", C.vox_enc_set_complexity(e.st, C.opus_int32(c)))
}

// Lookahead 返回编码器的算法延迟（样本数，按创建时的采样率）。
func (e *Encoder) Lookahead() (int, error) {
	var v C.opus_int32
	if err := e.ctl("get_lookahead", C.vox_enc_lookahead(e.st, &v)); err != nil {
		return 0, err
	}
	return int(v), nil
}

// Close 释放编码器。重复调用无害。
func (e *Encoder) Close() {
	if e.st == nil {
		return
	}
	e.cleanup.Stop()
	C.opus_encoder_destroy(e.st)
	e.st = nil
}

// Decoder 把 Opus 包解成 PCM16。
type Decoder struct {
	st       *C.OpusDecoder
	rate     int
	channels int
	cleanup  runtime.Cleanup
}

// NewDecoder 创建解码器。输出采样率与声道数和编码端无关：libopus 会按这里的设置输出。
func NewDecoder(rate, channels int) (*Decoder, error) {
	if !ValidRate(rate) || channels < 1 || channels > 2 {
		return nil, fmt.Errorf("opus: 不支持的格式 %d Hz × %d 声道", rate, channels)
	}
	var code C.int
	st := C.opus_decoder_create(C.opus_int32(rate), C.int(channels), &code)
	if code != C.OPUS_OK {
		return nil, opusErr("decoder_create", code)
	}
	d := &Decoder{st: st, rate: rate, channels: channels}
	d.cleanup = runtime.AddCleanup(d, func(p *C.OpusDecoder) { C.opus_decoder_destroy(p) }, st)
	return d, nil
}

func (d *Decoder) decode(op string, pkt []byte, pcm []int16, fec int) (int, error) {
	if d.st == nil {
		return 0, errors.New("opus: decoder closed")
	}
	if len(pcm) < d.channels {
		return 0, errors.New("opus: decode: 输出缓冲太小")
	}
	var data *C.uchar
	if len(pkt) > 0 {
		data = (*C.uchar)(unsafe.Pointer(&pkt[0]))
	}
	n := C.opus_decode(d.st, data, C.opus_int32(len(pkt)), (*C.opus_int16)(unsafe.Pointer(&pcm[0])),
		C.int(len(pcm)/d.channels), C.int(fec))
	if n < 0 {
		return 0, opusErr(op, n)
	}
	return int(n), nil
}

// Decode 解一个包，返回每声道样本数。pcm 至少要放得下 120 ms（rate*0.12*channels）。
func (d *Decoder) Decode(pkt []byte, pcm []int16) (int, error) {
	if len(pkt) == 0 {
		return 0, errors.New("opus: decode: 空包")
	}
	return d.decode("decode", pkt, pcm, 0)
}

// DecodeFEC 用 pkt 里携带的带内 FEC 重建它前面那个丢失的帧。
// 帧长由 len(pcm)/channels 决定，应等于丢失帧的长度；pkt 没有 FEC 数据时 libopus 退化为丢包隐藏。
// 之后仍要用 Decode 正常解 pkt 本身。
func (d *Decoder) DecodeFEC(pkt []byte, pcm []int16) (int, error) {
	return d.decode("decode_fec", pkt, pcm, 1)
}

// DecodePLC 为一个丢失的帧做丢包隐藏，帧长由 len(pcm)/channels 决定（须为 2.5 ms 的整数倍）。
func (d *Decoder) DecodePLC(pcm []int16) (int, error) {
	return d.decode("plc", nil, pcm, 0)
}

// Close 释放解码器。重复调用无害。
func (d *Decoder) Close() {
	if d.st == nil {
		return
	}
	d.cleanup.Stop()
	C.opus_decoder_destroy(d.st)
	d.st = nil
}

// PacketSamples 返回一个 Opus 包在 rate 采样率下的每声道样本数（不解码）。
func PacketSamples(pkt []byte, rate int) (int, error) {
	if len(pkt) == 0 {
		return 0, errors.New("opus: 空包")
	}
	n := C.opus_packet_get_nb_samples((*C.uchar)(unsafe.Pointer(&pkt[0])), C.opus_int32(len(pkt)), C.opus_int32(rate))
	if n < 0 {
		return 0, opusErr("packet_get_nb_samples", n)
	}
	return int(n), nil
}
