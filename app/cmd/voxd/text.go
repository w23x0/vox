//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/w23x0/Vox/app/desktop"
)

// readSecret 读一行。标准输入是终端时关掉回显，读完恢复。
func readSecret(in io.Reader, out io.Writer, channel string) (string, error) {
	if f, ok := in.(*os.File); ok {
		fd := int(f.Fd())
		if old, err := unix.IoctlGetTermios(fd, unix.TCGETS); err == nil {
			silent := *old
			silent.Lflag &^= unix.ECHO
			if err := unix.IoctlSetTermios(fd, unix.TCSETS, &silent); err != nil {
				return "", err
			}
			defer func() {
				unix.IoctlSetTermios(fd, unix.TCSETS, old)
				fmt.Fprintln(out)
			}()
			fmt.Fprintf(out, "粘贴 %s 的密钥后按回车（不会显示）：", channel)
		}
	}
	line, err := bufio.NewReader(io.LimitReader(in, 4096)).ReadString('\n')
	if line = strings.TrimSpace(line); line != "" {
		return line, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return "", errors.New("没有读到密钥")
}

// settingsPatch 把 名称=值 转成 updateSettings 的参数。数字和 true/false 按 JSON 读，其余当文字。
// 名称和取值由桌面服务检查。
func settingsPatch(args []string) (map[string]json.RawMessage, error) {
	patch := map[string]json.RawMessage{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%q 应写成 名称=值", a)
		}
		raw := json.RawMessage(v)
		var parsed any
		if json.Unmarshal(raw, &parsed) != nil {
			raw, _ = json.Marshal(v)
		}
		switch parsed.(type) {
		case nil, map[string]any, []any: // 空值和复合值不是设置的写法，当文字交给服务检查
			raw, _ = json.Marshal(v)
		}
		patch[k] = raw
	}
	return patch, nil
}

func printStatus(w io.Writer, st desktop.State) {
	printDictation(w, st.Dictation)
	printHotkey(w, st)
	model := st.Settings.Model
	if i := slices.IndexFunc(st.Models, func(m desktop.TranscribeModel) bool { return m.Profile == model }); i >= 0 {
		if why := st.Models[i].Unavailable; why != "" {
			model += "（" + why + "）"
		}
	} else if model == "" {
		model = "还没有选，用 voxd models 查看，用 voxd set model=… 选择"
	} else {
		model += "（已经不在了）"
	}
	fmt.Fprintln(w, "模型  ", model)
	for _, problem := range []string{st.SettingsError, st.Channels.Error} {
		if problem != "" {
			fmt.Fprintln(w, "问题  ", problem)
		}
	}
}

func printDictation(w io.Writer, d desktop.DictationStatus) {
	state := map[string]string{"idle": "空闲", "recording": "正在录音", "transcribing": "正在识别"}[d.State]
	if d.State == "recording" {
		state += "，" + time.Since(d.Since).Round(time.Second).String()
	}
	fmt.Fprintln(w, "状态  ", state)
	if d.Last != nil {
		fmt.Fprintln(w, "上一段", strings.TrimSpace(d.Last.Message+" "+d.Last.Text))
	}
}

func printHotkey(w io.Writer, st desktop.State) {
	h := st.Hotkey
	text := "没有启用，用 voxd hotkey on 启用"
	switch {
	case h.Checking:
		text = "正在检查桌面是否支持"
	case h.Binding:
		text = "等你在桌面弹出的窗口里选键"
	case h.Active && h.Trigger == "":
		text = "已启用，但还没有按键，请到系统的快捷键设置里给 Vox 分配"
	case h.Active:
		how := "按住说话，松开结束"
		if st.Settings.HotkeyMode == desktop.HotkeyToggle {
			how = "按一下开始，再按一下结束"
		}
		text = h.Trigger + "，" + how
	case h.Error != "":
		text = h.Error
	case !h.Supported:
		text = h.Reason
	}
	fmt.Fprintln(w, "热键  ", text)
}

func printModels(w io.Writer, st desktop.State) {
	for _, m := range st.Models {
		mark, note := " ", ""
		if m.Profile == st.Settings.Model {
			mark = "*"
		}
		if m.Realtime {
			note = "  边说边识别"
		}
		if m.Unavailable != "" {
			note += "  " + m.Unavailable
		}
		fmt.Fprintf(w, "%s %s%s\n", mark, m.Profile, note)
	}
}

func printSettings(w io.Writer, st desktop.State) {
	raw, _ := json.Marshal(st.Settings)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(w, "%s=%s\n", name, strings.Trim(string(fields[name]), `"`))
	}
}

func printHistory(w io.Writer, p desktop.HistoryPage) {
	for _, e := range slices.Backward(p.Entries) {
		text := e.Text
		if e.Error != "" {
			text = "识别失败，" + e.Error
		}
		fmt.Fprintf(w, "%s  %.1fs → %.1fs  %s\n", e.Time.Local().Format("01-02 15:04"), float64(e.DurationMs)/1000, float64(e.LatencyMs)/1000, text)
	}
	if p.Error != "" {
		fmt.Fprintln(w, p.Error)
	} else if len(p.Entries) == 0 {
		fmt.Fprintln(w, "没有记录")
	}
}

func printDiagnosis(w io.Writer, d desktop.Diagnosis) {
	for _, c := range d.Checks {
		fmt.Fprintf(w, "%s  %s  %s\n", map[string]string{"ok": "正常", "warn": "注意", "error": "有问题"}[c.Status], c.Name, c.Detail)
		if c.Hint != "" {
			fmt.Fprintln(w, "      "+c.Hint)
		}
	}
}
