package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// 音频服务不可用时，「开始」要立刻给出明确的错误，而不是卡住或报一串英文。
// PULSE_SERVER 指向临时目录里不存在的 socket：只会连不上，不会碰到任何真实的音频服务器。
func TestStartWithoutAudioServer(t *testing.T) {
	t.Setenv("PULSE_SERVER", "unix:"+t.TempDir()+"/no-such-server")
	sys := audio.OpenBackground()
	defer sys.Close()
	if err := sys.Status(); !errors.Is(err, audio.ErrDisconnected) {
		t.Fatalf("Status 应为 ErrDisconnected，实际 %v", err)
	}

	clearKeyEnv(t)
	s := &VoxService{sys: sys, eng: engine.New(nil), running: map[pipeline.Kind]*pipeline.Pipeline{},
		channels: channel.Defaults(), keys: map[string]string{"dashscope": "sk-test"}}
	if err := s.rebuild(); err != nil {
		t.Fatal(err)
	}
	if st := s.AudioStatus(); st.OK || st.Detail == "" {
		t.Fatalf("AudioStatus 应为不可用且带原因，实际 %+v", st)
	}
	for _, cfg := range []pipeline.Config{
		{Kind: pipeline.Listen, Program: "firefox", Target: "zh", Captions: true, Audio: true},
		{Kind: pipeline.Speak, Target: "en", Captions: true, Audio: true},
	} {
		t0 := time.Now()
		err := s.Start(cfg)
		if err == nil || !strings.Contains(err.Error(), "音频服务不可用") {
			t.Fatalf("%s：应报音频服务不可用，实际 %v", cfg.Kind, err)
		}
		if d := time.Since(t0); d > 200*time.Millisecond {
			t.Fatalf("%s：Start 耗时 %v，应立即失败", cfg.Kind, d)
		}
	}
	if _, err := s.Programs(); err == nil || !strings.Contains(err.Error(), "音频服务不可用") {
		t.Fatalf("Programs 应报音频服务不可用，实际 %v", err)
	}
}

// 换密钥（rebuild）不重建租户、不打断正在进行的会话；之后开的会话用新配置。
func TestRebuildKeepsSessions(t *testing.T) {
	clearKeyEnv(t)
	s := &VoxService{eng: engine.New(nil), running: map[pipeline.Kind]*pipeline.Pipeline{},
		channels: channel.Defaults(), keys: map[string]string{}}
	if err := s.rebuild(); err != nil {
		t.Fatal(err)
	}
	ten := s.tenant
	if ten == nil || len(ten.Profiles()) != 0 {
		t.Fatalf("没有密钥时应有一个空租户，实际 %v", ten)
	}
	// 没有模型也交给节点入口：对方节点调好（起点调）、只发字幕过来时本机不需要模型。
	if got, err := s.currentTenant(); err != nil || got != ten {
		t.Fatalf("空租户也该交给节点入口：%v %v", got, err)
	}
	s.keys["dashscope"] = "sk-test"
	if err := s.rebuild(); err != nil {
		t.Fatal(err)
	}
	if s.tenant != ten || len(ten.Profiles()) == 0 {
		t.Fatalf("rebuild 应原地换 profile，tenant 变了或没有模型：%v", ten.Profiles())
	}
	name := ten.Profiles()[0].Name
	sess, err := ten.Open(context.Background(), engine.OpenOptions{Profile: name, Mode: contract.Duplex})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Cancel()
	delete(s.keys, "dashscope")
	if err := s.rebuild(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sess.Done():
		t.Fatal("rebuild 打断了正在进行的会话")
	default:
	}
	if len(ten.Profiles()) != 0 {
		t.Fatalf("删掉密钥后新会话不该再有模型：%v", ten.Profiles())
	}
}
