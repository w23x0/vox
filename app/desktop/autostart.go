package desktop

import (
	"bufio"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Autostart 管登录时自动启动：XDG 自启项 <Dir>/vox.desktop（各桌面环境登录时都读这个目录）。
// 两套外壳共用这一个文件，打开自启时写当前外壳的命令，关掉时删文件。
type Autostart struct {
	Dir   string
	Shell string
	Exec  []string
}

// AutostartState 是自启的现状。
type AutostartState struct {
	Enabled bool   `json:"enabled"`
	Shell   string `json:"shell,omitempty"` // 自启项是哪个外壳写的（不认识时为空）
	Exec    string `json:"exec,omitempty"`  // 自启项里的命令行
	Error   string `json:"error,omitempty"` // 读不出来
}

// BackgroundFlag 加在自启命令后面：登录时启动只进托盘，不弹窗口。
const BackgroundFlag = "--background"

const shellKey = "X-Vox-Shell"

func (a Autostart) path() string { return filepath.Join(a.Dir, "vox.desktop") }

// State 读自启项。文件不存在 = 没开；Hidden=true 或 X-GNOME-Autostart-enabled=false 也算没开
// （用户在桌面环境的「启动应用」里关掉时会这样写）。
func (a Autostart) State() AutostartState {
	b, err := os.ReadFile(a.path())
	if errors.Is(err, fs.ErrNotExist) {
		return AutostartState{}
	}
	if err != nil {
		return AutostartState{Error: err.Error()}
	}
	st := AutostartState{Enabled: true}
	sc := bufio.NewScanner(bytes.NewReader(b))
	group := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			group = line
			continue
		}
		if group != "[Desktop Entry]" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Exec":
			st.Exec = strings.TrimSpace(v)
		case shellKey:
			st.Shell = strings.TrimSpace(v)
		case "Hidden":
			if strings.TrimSpace(v) == "true" {
				st.Enabled = false
			}
		case "X-GNOME-Autostart-enabled":
			if strings.TrimSpace(v) == "false" {
				st.Enabled = false
			}
		}
	}
	return st
}

// Set 打开（写自启项，指向当前外壳）或关掉（删自启项）。
func (a Autostart) Set(on bool) error {
	if !on {
		err := os.Remove(a.path())
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(a.Exec) == 0 {
		return errors.New("autostart: 没有可执行的命令")
	}
	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return err
	}
	argv := append(append([]string{}, a.Exec...), BackgroundFlag)
	var b strings.Builder
	b.WriteString("[Desktop Entry]\nType=Application\nName=Vox\nComment=Vox 常驻托盘\n")
	b.WriteString("Exec=" + execLine(argv) + "\n")
	b.WriteString("Terminal=false\nX-GNOME-Autostart-enabled=true\n")
	b.WriteString(shellKey + "=" + a.Shell + "\n")
	tmp := a.path() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, a.path())
}

// execLine 按 Desktop Entry 规范拼 Exec：含空白或保留字符的参数加双引号，引号里的 " ` $ \ 前加反斜杠；
// % 写成 %%（% 开头的是字段代码）。另外，规范要求 desktop 文件的值里反斜杠本身再转义一次。
func execLine(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		arg = strings.ReplaceAll(arg, "%", "%%")
		if arg == "" || strings.ContainsAny(arg, " \t\n\"'\\><~|&;$*?#()`") {
			var q strings.Builder
			q.WriteByte('"')
			for _, r := range arg {
				if strings.ContainsRune("\"`$\\", r) {
					q.WriteByte('\\')
				}
				q.WriteRune(r)
			}
			q.WriteByte('"')
			arg = q.String()
		}
		parts[i] = strings.ReplaceAll(arg, `\`, `\\`)
	}
	return strings.Join(parts, " ")
}
