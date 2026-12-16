package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// 用非默认采样率，且只在输入关闭后发送定稿和译音。
type fileLoop struct{}

func init()                                                   { contract.Register("voxpipe-test-file-loop", fileLoop{}) }
func (fileLoop) Open(json.RawMessage) (contract.Model, error) { return fileLoop{}, nil }
func (fileLoop) Spec() contract.Spec {
	return contract.Spec{
		Modes:         []contract.Mode{contract.Duplex},
		AudioIn:       &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 8000, Channels: 1},
		AudioOut:      &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 22050, Channels: 1},
		LiveTranslate: &contract.LiveTranslate{AutoSource: true, TextOnly: true},
	}
}

var errTestConnect = errors.New("模拟握手失败")

func (fileLoop) Run(ctx context.Context, c contract.Call) error {
	var params map[string]string
	if err := json.Unmarshal(c.Params, &params); err != nil {
		return err
	}
	to := params["target_language"]
	if to == "fail" {
		return errTestConnect
	}
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	var pcm []byte
	for f := range c.In {
		pcm = append(pcm, f.Data...)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if params["modality"] != "text" {
		if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm}); err != nil {
			return err
		}
	}
	data, _ := json.Marshal(contract.Caption{ID: "same", Role: contract.CaptionTarget, Text: fmt.Sprintf("%s/%s/%s", pcm, to, params["modality"]), Final: true})
	return c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: data})
}

func TestFilePlans(t *testing.T) {
	dir := t.TempDir()
	// 模拟解码器，校验采样率并把测试参数当作一小段 PCM。
	bin := filepath.Join(dir, "decode")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
[ "$5" = "aa" ] || [ "$5" = "bb" ] || exit 1
[ "${11}" = 8000 ] || exit 1
printf '%s' "$5"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOX_FFMPEG", bin)
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	tenant, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"file": {Driver: "voxpipe-test-file-loop"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(name, to string, tts bool) (string, error) {
		path := filepath.Join(dir, name+".jsonl")
		ins := parseInputs([]string{"aa", "speak:bb"}, "zh", to)
		err := recordFiles(ctx, tenant, "file", ins, "auto", path, tts)
		if left := tenant.Sessions(); len(left) != 0 {
			t.Fatalf("留下会话: %v", left)
		}
		return path, err
	}
	for _, tts := range []bool{false, true} {
		name := fmt.Sprint("rec-", tts)
		path, err := run(name, "en", tts)
		if err != nil {
			t.Fatal(err)
		}
		all, err := captionfeed.Load(path)
		if err != nil || len(all) != 2 {
			t.Fatalf("字幕: %v, %v", all, err)
		}
		want := map[string]string{"listen": "aa/zh/", "speak": "bb/en/"}
		for _, c := range all {
			text, ok := want[c.Stream]
			delete(want, c.Stream)
			if !tts {
				text += "text"
			}
			if !ok || !c.Final || c.Text != text {
				t.Fatalf("交付错误: %+v", c)
			}
			wav, err := os.ReadFile(filepath.Join(dir, name+"."+c.Stream+".tts.wav"))
			if !tts {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("没有请求译音却写入了 WAV: %v", err)
				}
			} else if err != nil || len(wav) < 46 || binary.LittleEndian.Uint32(wav[24:]) != 22050 || !bytes.HasSuffix(wav, []byte(text[:2])) {
				t.Fatalf("译音: %v, %v", wav, err)
			}
		}
	}
	path, err := run("fail", "fail", true)
	if !errors.Is(err, errTestConnect) {
		t.Fatalf("未交付握手错误: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("未全部就绪却开始录制")
	}
}

func TestUnnamedFilesStaySeparate(t *testing.T) {
	ins := parseInputs([]string{"a", "b", "speak:c"}, "zh", "en")
	if ins[0].stream != "listen" || ins[1].stream != "listen-2" || ins[1].to != "zh" || ins[2].stream != "speak" || ins[2].to != "en" {
		t.Fatal(ins)
	}
}

func TestDecodeGeneratedPCM(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("需要本机 ffmpeg")
	}
	t.Setenv("VOX_FFMPEG", bin)
	path := filepath.Join(t.TempDir(), "tone.wav")
	track := ttsTrack{rate: 16000, pcm: bytes.Repeat([]byte{1, 2, 3, 4}, 1600)}
	if err := track.write(path); err != nil {
		t.Fatal(err)
	}
	pcm, err := decode(t.Context(), path, 8000)
	if err != nil || len(pcm) != len(track.pcm)/2 {
		t.Fatalf("解码长度 %d, %v", len(pcm), err)
	}
}
