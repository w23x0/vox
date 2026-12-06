package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureDesktopEntry(t *testing.T) {
	home, sys := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("XDG_DATA_DIRS", sys)
	own := filepath.Join(home, "applications", "x.y.desktop")

	if wrote, err := ensureDesktopEntry("x.y"); err != nil || !wrote {
		t.Fatalf("应新写：%v %v", wrote, err)
	}
	b, _ := os.ReadFile(own)
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	if !strings.Contains(string(b), `Exec="`+exe+`"`) || !strings.Contains(string(b), generatedMark) {
		t.Fatalf("内容不对：\n%s", b)
	}
	if wrote, _ := ensureDesktopEntry("x.y"); wrote {
		t.Fatal("内容没变不该重写")
	}

	// 我们写的旧文件（Exec 过时）会被更新；用户自己的文件不碰。
	_ = os.WriteFile(own, []byte("[Desktop Entry]\nExec=/old\n"+generatedMark+"\n"), 0o644)
	if wrote, _ := ensureDesktopEntry("x.y"); !wrote {
		t.Fatal("过时的自生成文件应改写")
	}
	_ = os.WriteFile(own, []byte("[Desktop Entry]\nExec=/mine\n"), 0o644)
	if wrote, _ := ensureDesktopEntry("x.y"); wrote {
		t.Fatal("用户自己的文件不该改")
	}

	// 系统里装了同名文件：什么都不写。
	_ = os.Remove(own)
	_ = os.MkdirAll(filepath.Join(sys, "applications"), 0o755)
	_ = os.WriteFile(filepath.Join(sys, "applications", "x.y.desktop"), []byte("[Desktop Entry]\n"), 0o644)
	if wrote, _ := ensureDesktopEntry("x.y"); wrote {
		t.Fatal("系统已有时不该写")
	}
	if _, err := os.Stat(own); err == nil {
		t.Fatal("系统已有时不该写")
	}
}

func TestDesktopEntryQuoting(t *testing.T) {
	got := desktopEntry(`/opt/a "b"/$x\y`)
	if !strings.Contains(got, `Exec="/opt/a \\"b\\"/\\$x\\\\y"`) {
		t.Fatalf("Exec 转义不对：%s", got)
	}
}
