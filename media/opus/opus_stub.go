//go:build !cgo || noopus

package opus

// Available 报告本次构建能否编解码 Opus。
const Available = false

// Version 在桩实现里返回空串。
func Version() string { return "" }

// Encoder 是桩：构造总是失败。
type Encoder struct{}

// NewEncoder 总是返回 ErrUnavailable。
func NewEncoder(rate, channels int, app Application) (*Encoder, error) { return nil, ErrUnavailable }

func (e *Encoder) Encode(pcm []int16, out []byte) (int, error) { return 0, ErrUnavailable }
func (e *Encoder) SetBitrate(bps int) error                    { return ErrUnavailable }
func (e *Encoder) SetInbandFEC(on bool) error                  { return ErrUnavailable }
func (e *Encoder) SetPacketLossPerc(p int) error               { return ErrUnavailable }
func (e *Encoder) SetComplexity(c int) error                   { return ErrUnavailable }
func (e *Encoder) Lookahead() (int, error)                     { return 0, ErrUnavailable }
func (e *Encoder) Close()                                      {}

// Decoder 是桩：构造总是失败。
type Decoder struct{}

// NewDecoder 总是返回 ErrUnavailable。
func NewDecoder(rate, channels int) (*Decoder, error) { return nil, ErrUnavailable }

func (d *Decoder) Decode(pkt []byte, pcm []int16) (int, error)    { return 0, ErrUnavailable }
func (d *Decoder) DecodeFEC(pkt []byte, pcm []int16) (int, error) { return 0, ErrUnavailable }
func (d *Decoder) DecodePLC(pcm []int16) (int, error)             { return 0, ErrUnavailable }
func (d *Decoder) Close()                                         {}

// PacketSamples 总是返回 ErrUnavailable。
func PacketSamples(pkt []byte, rate int) (int, error) { return 0, ErrUnavailable }
