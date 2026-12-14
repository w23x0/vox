package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// 测试把自己当 voxdesktop 子进程跑（VOXDESKTOP_AS_MAIN=1），HOME / XDG 目录全指到临时目录，不碰真实配置；
// DBUS_SESSION_BUS_ADDRESS 指向不存在的地址，托盘按「没有」算。
func TestMain(m *testing.M) {
	if os.Getenv("VOXDESKTOP_AS_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func start(t *testing.T, env []string, args ...string) (*exec.Cmd, *json.Encoder, *bufio.Scanner, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-exec", `["/x/electron","/x/app"]`}, args...)...)
	cmd.Env = append(env, "VOXDESKTOP_AS_MAIN=1")
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, json.NewEncoder(stdin), bufio.NewScanner(stdout), func() { stdin.Close() }
}

// next 读下一条回复或外壳事件，跳过核心推的事件（{"event":"core",...}，时机不定）。
func next(t *testing.T, sc *bufio.Scanner) map[string]any {
	t.Helper()
	for {
		if !sc.Scan() {
			t.Fatal("子进程没有输出：", sc.Err())
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m["event"] != "core" {
			return m
		}
	}
}

func TestHost(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "run")
	os.Mkdir(run, 0o700)
	env := []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "XDG_RUNTIME_DIR=" + run, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "nobus")}

	first, req, res, closeIn := start(t, env, "-background")
	if m := next(t, res); m["event"] != "ready" || m["tray"] != false || m["show"] != true {
		t.Fatalf("没有托盘时即使 -background 也要开窗口：%v", m)
	}
	req.Encode(map[string]any{"id": 7, "method": "setAutostart", "params": map[string]bool{"enabled": true}})
	m := next(t, res)
	st, _ := m["result"].(map[string]any)
	auto, _ := st["autostart"].(map[string]any)
	if m["id"] != float64(7) || auto["enabled"] != true || auto["exec"] != "/x/electron /x/app --background" {
		t.Fatalf("setAutostart：%v", m)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "autostart", "vox.desktop")); err != nil {
		t.Fatal(err)
	}
	req.Encode(map[string]any{"id": 8, "method": "nope"})
	if m := next(t, res); m["id"] != float64(8) || m["error"] == nil {
		t.Fatalf("不支持的方法应当回 error：%v", m)
	}

	// 第二个进程：叫出第一个的窗口后自己退出。
	second, _, res2, _ := start(t, env)
	if m := next(t, res2); m["event"] != "running" {
		t.Fatalf("第二个进程：%v", m)
	}
	if err := second.Wait(); err != nil {
		t.Fatal(err)
	}
	if m := next(t, res); m["event"] != "activate" {
		t.Fatalf("第一个进程应当收到 activate：%v", m)
	}

	// 关掉标准输入 = Electron 退出：子进程应当马上退出。
	closeIn()
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		first.Process.Kill()
		t.Fatal("标准输入关闭后子进程没有退出")
	}
}
