// Package wav 读写 WAV（RIFF/WAVE）文件，纯 Go。
//
// 只做兼容接口要用的两件事：把上传的 WAV 解成 16 位 PCM（Decode），把模型出的 16 位 PCM 包成 WAV（Encode）。
// 读：PCM 整数 8 / 16 / 24 / 32 位、IEEE 浮点 32 / 64 位，WAVE_FORMAT_EXTENSIBLE 里包的这几种也认；
// 其余编码（A-law、μ-law、ADPCM……）报错。不是 WAV 的数据报 ErrNotWAV，调用方据此提示「只收 WAV」。
package wav

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// ErrNotWAV：数据不是 RIFF/WAVE 文件。
var ErrNotWAV = errors.New("wav: not a RIFF/WAVE file")

// Format 是一路 PCM 的采样率和声道数。
type Format struct {
	Rate     int
	Channels int
}

const (
	fmtPCM        = 1
	fmtFloat      = 3
	fmtExtensible = 0xFFFE
)

// IsWAV 报告 b 是否以 RIFF/WAVE 文件头开始。
func IsWAV(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

// Decode 解析整个 WAV 文件，返回交织的 16 位样本（多声道时按声道交织）和格式。
func Decode(b []byte) ([]int16, Format, error) {
	if !IsWAV(b) {
		return nil, Format{}, ErrNotWAV
	}
	var (
		f        Format
		code     int
		bits     int
		haveFmt  bool
		data     []byte
		haveData bool
	)
	for p := 12; p+8 <= len(b); {
		id := string(b[p : p+4])
		size := int(binary.LittleEndian.Uint32(b[p+4:]))
		body := b[p+8:]
		if size > len(body) || size < 0 {
			// 边录边写的 WAV 常把 data 长度写成 0xFFFFFFFF：data 块取到文件末尾，别的块算坏文件
			if id != "data" {
				return nil, Format{}, fmt.Errorf("wav: chunk %q is truncated", id)
			}
			size = len(body)
		}
		body = body[:size]
		switch id {
		case "fmt ":
			if size < 16 {
				return nil, Format{}, errors.New("wav: fmt chunk too short")
			}
			code = int(binary.LittleEndian.Uint16(body[0:]))
			f.Channels = int(binary.LittleEndian.Uint16(body[2:]))
			f.Rate = int(binary.LittleEndian.Uint32(body[4:]))
			bits = int(binary.LittleEndian.Uint16(body[14:]))
			if code == fmtExtensible {
				if size < 40 {
					return nil, Format{}, errors.New("wav: extensible fmt chunk too short")
				}
				code = int(binary.LittleEndian.Uint16(body[24:])) // SubFormat GUID 的前两个字节就是格式码
			}
			haveFmt = true
		case "data":
			data, haveData = body, true
		}
		p += 8 + size + size&1 // 块按偶数字节对齐
	}
	switch {
	case !haveFmt:
		return nil, Format{}, errors.New("wav: no fmt chunk")
	case !haveData:
		return nil, Format{}, errors.New("wav: no data chunk")
	case f.Channels <= 0 || f.Rate <= 0:
		return nil, Format{}, fmt.Errorf("wav: bad format: %d Hz, %d channels", f.Rate, f.Channels)
	}
	var conv func([]byte) int16
	switch {
	case code == fmtPCM && bits == 8:
		conv = func(s []byte) int16 { return int16(int(s[0])-128) << 8 }
	case code == fmtPCM && bits == 16:
		conv = func(s []byte) int16 { return int16(binary.LittleEndian.Uint16(s)) }
	case code == fmtPCM && bits == 24:
		conv = func(s []byte) int16 { return int16(uint16(s[1]) | uint16(s[2])<<8) }
	case code == fmtPCM && bits == 32:
		conv = func(s []byte) int16 { return int16(binary.LittleEndian.Uint32(s) >> 16) }
	case code == fmtFloat && bits == 32:
		conv = func(s []byte) int16 { return floatTo16(float64(math.Float32frombits(binary.LittleEndian.Uint32(s)))) }
	case code == fmtFloat && bits == 64:
		conv = func(s []byte) int16 { return floatTo16(math.Float64frombits(binary.LittleEndian.Uint64(s))) }
	default:
		return nil, Format{}, fmt.Errorf("wav: unsupported encoding (format %d, %d bits); only integer PCM and IEEE float are supported", code, bits)
	}
	step := bits / 8
	frame := step * f.Channels
	n := len(data) / frame * f.Channels // 去掉不完整的尾帧
	out := make([]int16, n)
	for i := range out {
		out[i] = conv(data[i*step:])
	}
	return out, f, nil
}

func floatTo16(v float64) int16 {
	v = math.Round(v * 32767)
	return int16(max(-32768, min(32767, v)))
}

// Mono 把交织的多声道样本平均成单声道；channels == 1 时原样返回。
func Mono(s []int16, channels int) []int16 {
	if channels <= 1 {
		return s
	}
	out := make([]int16, len(s)/channels)
	for i := range out {
		sum := 0
		for c := range channels {
			sum += int(s[i*channels+c])
		}
		out[i] = int16(sum / channels)
	}
	return out
}

// Encode 把 16 位小端 PCM（交织）包成 WAV 文件。
func Encode(pcm []byte, f Format) []byte {
	b := make([]byte, 44, 44+len(pcm))
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+len(pcm)))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], fmtPCM)
	binary.LittleEndian.PutUint16(b[22:], uint16(f.Channels))
	binary.LittleEndian.PutUint32(b[24:], uint32(f.Rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(f.Rate*f.Channels*2))
	binary.LittleEndian.PutUint16(b[32:], uint16(f.Channels*2))
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(len(pcm)))
	return append(b, pcm...)
}
