package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 节点之间代调用过的旧参数明确报错，不悄悄忽略；没有模型时也不再去请对方代调。
func TestRemovedPeerFlags(t *testing.T) {
	for _, args := range [][]string{{"-force", "peer"}, {"-force=self"}, {"-text"}} {
		if err := cmdSpeak(args); err == nil || !strings.Contains(err.Error(), "已移除") {
			t.Errorf("vox speak %v: %v", args, err)
		}
	}
	if err := cmdSpeak([]string{"-url", "ws://127.0.0.1:1/v1/node"}); err == nil || !strings.Contains(err.Error(), "-profile 必填") {
		t.Errorf("没有模型: %v", err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-node", "-peer-token"}, {"-node", "-peer-own", "echo"}} {
		home := t.TempDir()
		c := exec.CommandContext(t.Context(), binary, append([]string{"-test.run=^TestVoxProcess$", "--"}, args...)...)
		c.Dir = home
		c.Env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "VOX_TEST_PROCESS=1"}
		if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "已移除") {
			t.Errorf("vox %v: %v\n%.300s", args, err, out)
		}
	}
}
