//go:build linux

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/desktop"
)

// 测试程序自己充当 voxd，跑真实的启动、套接字和退出。
func TestMain(m *testing.M) {
	if os.Getenv("VOXD_TEST_PROCESS") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type sandbox struct {
	t   *testing.T
	env []string
}

// 配置、会话总线、音频和显示都指向临时目录，不碰用户的桌面和设备。
func newSandbox(t *testing.T) sandbox {
	dir := t.TempDir()
	run, err := os.MkdirTemp("", "voxd") // 套接字路径有长度上限，不用嵌套很深的测试目录
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	return sandbox{t, []string{
		"VOXD_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0", "PATH=" + dir, "HOME=" + dir,
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "XDG_DATA_HOME=" + filepath.Join(dir, "data"),
		"XDG_RUNTIME_DIR=" + run, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "no-bus"),
		"PULSE_SERVER=unix:" + filepath.Join(dir, "no-pulse"),
	}}
}

func (s sandbox) command(args ...string) *exec.Cmd {
	s.t.Helper()
	self, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	cmd := exec.CommandContext(s.t.Context(), self, args...)
	cmd.Env = s.env
	return cmd
}

func (s sandbox) run(stdin string, args ...string) (string, error) {
	s.t.Helper()
	cmd := s.command(args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s sandbox) ok(want, stdin string, args ...string) string {
	s.t.Helper()
	out, err := s.run(stdin, args...)
	if err != nil || !strings.Contains(out, want) {
		s.t.Fatalf("voxd %v 应成功并包含 %q，实际 %v\n%s", args, want, err, out)
	}
	return out
}

func (s sandbox) fails(want string, args ...string) {
	s.t.Helper()
	if out, err := s.run("", args...); err == nil || !strings.Contains(out, want) {
		s.t.Fatalf("voxd %v 应失败并包含 %q，实际 %v\n%s", args, want, err, out)
	}
}

func (s sandbox) start() *exec.Cmd {
	s.t.Helper()
	cmd := s.command(desktop.BackgroundFlag)
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := s.run("", "status"); err == nil {
			return cmd
		}
		if time.Now().After(deadline) {
			s.t.Fatal("voxd 没有启动")
		}
	}
}

func TestResidentCommands(t *testing.T) {
	const secret = "sk-voxd-test-secret"
	var authorized bool
	asr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorized = r.Header.Get("Authorization") == "Bearer "+secret
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"output":{"choices":[{"message":{"content":[{"text":"通路正常"}]}}]},"usage":{}}`))
	}))
	defer asr.Close()

	s := newSandbox(t)
	s.fails("没有在运行", "status")
	first := s.start()
	s.ok("已经在运行", "")
	s.ok("还没有选", "", "status")
	s.ok("未填写密钥", "", "models")
	if out := s.ok("已保存", secret+"\n", "key"); strings.Contains(out, secret) {
		t.Fatal("输出里带了密钥")
	}
	s.fails("没有读到密钥", "key")

	s.ok("hotkeyMode=toggle", "", "set", "model=dashscope/qwen-audio-3.1-asr-flash", "hotkeyMode=toggle", "maxSeconds=240")
	s.fails("录音时长", "set", "maxSeconds=1")
	s.fails("参数不对", "set", "hotkey=true") // 启用热键要走桌面授权，不能当普通设置改
	s.fails("名称=值", "set", "model")
	s.ok("* dashscope/qwen-audio-3.1-asr-flash\n", "", "models")
	s.fails("没有 nope", "nope")
	s.fails("参数不对", "status", "多余")

	// 走到真正发请求的那一步，上游换成本机的假服务。
	channel, _ := json.Marshal(map[string]any{"channel": map[string]any{
		"id": "dashscope", "name": "本机", "driver": "dashscope", "endpoint": asr.URL,
		"models": []map[string]string{{"id": "qwen-audio-3.1-asr-flash"}},
	}})
	s.ok(asr.URL, "", "call", "saveChannel", string(channel))
	s.ok("通路正常", "", "test")
	if !authorized {
		t.Fatal("没有用保存的密钥调用")
	}
	s.ok("没有记录", "", "history")
	s.ok("识别模型", "", "doctor")
	if ws := s.ok("", "", "call", "workspace"); strings.Contains(ws, `"id": "vox.dictation"`) {
		t.Fatal("没装插件时不应再有内置 dictate 页")
	}
	s.ok("已打开", "", "autostart", "on")
	s.ok("已关闭", "", "autostart", "off")

	s.ok("", "", "quit")
	if err := first.Wait(); err != nil {
		t.Fatal("没有正常退出", err)
	}
	s.fails("没有在运行", "status")

	// 重启后配置仍在，收到终止信号也能正常收尾。
	second := s.start()
	s.ok("maxSeconds=240", "", "set", "sentenceBreak=false")
	if err := second.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatal("收到终止信号后没有正常退出", err)
	}
}

// 用户能从命令行装上插件，并看到它提出的需求。
func TestResidentPlugin(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("需要 python3")
	}
	s := newSandbox(t)
	s.env = append(s.env, "PATH="+filepath.Dir(python)+":/usr/bin:/bin")
	s.start()
	osc, err := filepath.Abs("../../plugins/osc")
	if err != nil {
		t.Fatal(err)
	}
	path, _ := json.Marshal(map[string]string{"path": osc})
	s.ok("vox.osc", "", "call", "installPlugin", string(path))
	s.ok("vox.osc", "", "call", "enablePlugin", `{"id":"vox.osc","enabled":true}`)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(s.ok("", "", "call", "workspace"), "游戏里附近的所有人") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("没有看到插件的需求", s.ok("", "", "call", "workspace"))
		}
	}
}
