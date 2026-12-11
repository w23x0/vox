package wav

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"testing"
)

func pcm16(s ...int16) []byte {
	b := make([]byte, 2*len(s))
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	in := []int16{0, 1000, -1000, 32767, -32768, 5}
	got, f, err := Decode(Encode(pcm16(in...), Format{Rate: 16000, Channels: 2}))
	if err != nil {
		t.Fatal(err)
	}
	if f != (Format{Rate: 16000, Channels: 2}) || !slices.Equal(got, in) {
		t.Fatalf("got %v %+v", got, f)
	}
	if m := Mono(got, 2); !slices.Equal(m, []int16{500, 15883, -16381}) {
		t.Fatalf("mono %v", m)
	}
}

// build 拼一个任意格式的 WAV：fmt 块 + 一个多余的 LIST 块（奇数长度，测对齐）+ data 块。
func build(code, ch, rate, bits int, data []byte, dataSize uint32) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WAVE")
	fm := make([]byte, 16)
	binary.LittleEndian.PutUint16(fm[0:], uint16(code))
	binary.LittleEndian.PutUint16(fm[2:], uint16(ch))
	binary.LittleEndian.PutUint32(fm[4:], uint32(rate))
	binary.LittleEndian.PutUint16(fm[14:], uint16(bits))
	b = append(b, "fmt \x10\x00\x00\x00"...)
	b = append(b, fm...)
	b = append(b, "LIST\x03\x00\x00\x00abc\x00"...)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, dataSize)
	return append(b, data...)
}

func TestFormats(t *testing.T) {
	f32 := func(v float32) []byte { return binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)) }
	cases := []struct {
		name       string
		code, bits int
		data       []byte
		want       []int16
	}{
		{"u8", fmtPCM, 8, []byte{128, 255, 0}, []int16{0, 127 << 8, -128 << 8}},
		{"s24", fmtPCM, 24, []byte{0xff, 0x34, 0x12, 0x00, 0x00, 0x80}, []int16{0x1234, -32768}},
		{"s32", fmtPCM, 32, binary.LittleEndian.AppendUint32(nil, 0x12345678), []int16{0x1234}},
		{"f32", fmtFloat, 32, append(f32(0.5), f32(-2)...), []int16{16384, -32768}},
	}
	for _, c := range cases {
		got, f, err := Decode(build(c.code, 1, 8000, c.bits, c.data, uint32(len(c.data))))
		if err != nil || f.Rate != 8000 || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v %+v %v", c.name, got, f, err)
		}
	}
}

func TestStreamingSize(t *testing.T) {
	got, _, err := Decode(build(fmtPCM, 1, 8000, 16, pcm16(1, 2, 3), 0xFFFFFFFF))
	if err != nil || !slices.Equal(got, []int16{1, 2, 3}) {
		t.Fatalf("%v %v", got, err)
	}
}

func TestErrors(t *testing.T) {
	if _, _, err := Decode([]byte("ID3\x04 not a wav file")); !errors.Is(err, ErrNotWAV) {
		t.Fatalf("mp3: %v", err)
	}
	if _, _, err := Decode(build(6, 1, 8000, 8, []byte{1}, 1)); err == nil { // A-law
		t.Fatal("a-law should be rejected")
	}
	if _, _, err := Decode([]byte("RIFF\x00\x00\x00\x00WAVE")); err == nil {
		t.Fatal("empty wav should fail")
	}
}
