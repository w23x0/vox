package main

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/app/vrchat"
	"github.com/w23x0/Vox/contract"
)

// 服务层接线的真测：设置 → 聊天框输出 → 本机真实 UDP 端口收到 OSC 包。编码、切分、限频的细节测在 app/vrchat。

func udpSink(t *testing.T) (*net.UDPConn, int) {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, c.LocalAddr().(*net.UDPAddr).Port
}

// packets 收包直到安静 quiet 这么久。
func packets(c *net.UDPConn, quiet time.Duration) [][]byte {
	var out [][]byte
	buf := make([]byte, 65536)
	for {
		c.SetReadDeadline(time.Now().Add(quiet))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			return out
		}
		out = append(out, append([]byte(nil), buf[:n]...))
	}
}

// chatInputs 挑出 /chatbox/input 包里的文本（OSC 字符串在类型标签 ",sTF" 之后，NUL 结尾）。
func chatInputs(ps [][]byte) []string {
	prefix := []byte("/chatbox/input\x00\x00,sTF\x00\x00\x00\x00")
	var out []string
	for _, p := range ps {
		if rest, ok := bytes.CutPrefix(p, prefix); ok {
			out = append(out, string(rest[:bytes.IndexByte(rest, 0)]))
		}
	}
	return out
}

func caption(kind pipeline.Kind, text string) pipeline.Caption {
	return pipeline.Caption{Kind: kind, Caption: contract.Caption{Role: contract.CaptionTarget, ID: text, Text: text, Final: true}}
}

func TestSetVRChatWiring(t *testing.T) {
	a, portA := udpSink(t)
	b, portB := udpSink(t)
	s := &VoxService{}
	defer s.closeVRChat()

	// 默认设置：关闭，不发。
	cfg, err := s.SetVRChat(s.DefaultVRChatConfig())
	if err != nil || cfg.Enabled || cfg.Host != "127.0.0.1" || cfg.Port != 9000 || !cfg.Speak || cfg.Listen {
		t.Fatalf("default config %+v, %v", cfg, err)
	}
	s.feedVRChat(caption(pipeline.Speak, "off"))

	// 打开，发往 A：只发「说出去」。
	cfg.Enabled, cfg.Port = true, portA
	if _, err := s.SetVRChat(cfg); err != nil {
		t.Fatal(err)
	}
	s.feedVRChat(caption(pipeline.Listen, "别人说的话"))
	s.feedVRChat(caption(pipeline.Speak, "my words"))
	if got := chatInputs(packets(a, 200*time.Millisecond)); len(got) != 1 || got[0] != "my words" {
		t.Fatalf("A got %q", got)
	}

	// 改地址到 B：之后的句子发到 B，A 收不到。
	cfg.Port = portB
	if _, err := s.SetVRChat(cfg); err != nil {
		t.Fatal(err)
	}
	s.feedVRChat(caption(pipeline.Speak, "to B"))
	if got := chatInputs(packets(b, 200*time.Millisecond)); len(got) != 1 || got[0] != "to B" {
		t.Fatalf("B got %q", got)
	}
	if got := packets(a, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("A still receiving: %q", got)
	}

	// 无效端口：报错并保持关闭。
	bad := cfg
	bad.Port = 70000
	if got, err := s.SetVRChat(bad); err == nil || got.Enabled {
		t.Fatalf("bad port accepted: %+v %v", got, err)
	}
	s.feedVRChat(caption(pipeline.Speak, "after bad"))
	if got := packets(b, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("sent while disabled: %q", got)
	}

	// 空地址补成默认值。
	if got, _ := s.SetVRChat(vrchat.Config{}); got.Host != vrchat.DefaultHost || got.Port != vrchat.DefaultPort {
		t.Fatalf("normalize: %+v", got)
	}
}
