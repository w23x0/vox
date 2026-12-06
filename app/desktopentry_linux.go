//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 全局热键要求程序有 .desktop 文件：xdg-desktop-portal 只认有同名 .desktop 的 app id（见 app/shortcuts）。
// 发行包是一个 tar 包，不带安装步骤，所以用户启用全局热键时，若系统里还没有，就往
// ~/.local/share/applications 写一个最小的。副作用：启动器菜单里会出现「Vox」（指向当前这个可执行文件）。
// 只写 / 改带 X-Vox-Generated 标记的文件；系统或用户自己装的同名文件一律不碰。

const generatedMark = "X-Vox-Generated=true"

// ensureDesktopEntry 确保 appID.desktop 存在。返回 true 表示这次新写或改写了文件。
func ensureDesktopEntry(appID string) (bool, error) {
	name := appID + ".desktop"
	home := os.Getenv("XDG_DATA_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		home = filepath.Join(h, ".local", "share")
	}
	own := filepath.Join(home, "applications", name)

	dirs := os.Getenv("XDG_DATA_DIRS")
	if dirs == "" {
		dirs = "/usr/local/share:/usr/share"
	}
	for _, d := range strings.Split(dirs, ":") {
		if d == "" || filepath.Join(d, "applications", name) == own {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, "applications", name)); err == nil {
			return false, nil // 装好的发行包自带了
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return false, err
	}
	want := desktopEntry(exe)
	if old, err := os.ReadFile(own); err == nil {
		if !strings.Contains(string(old), generatedMark) || string(old) == want {
			return false, nil // 用户自己的文件，或已经是最新
		}
	}
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(own, []byte(want), 0o644); err != nil {
		return false, fmt.Errorf("写 %s 失败：%w", own, err)
	}
	return true, nil
}

func desktopEntry(exe string) string {
	// Exec 里的路径按规范加引号，并转义引号内的特殊字符。
	q := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", "$", `\\$`).Replace(exe)
	return "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=Vox\n" +
		"Comment=实时语音翻译\n" +
		"Exec=\"" + q + "\"\n" +
		"Terminal=false\n" +
		"Categories=AudioVideo;Utility;\n" +
		generatedMark + "\n"
}
