package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// 文字送到哪里。
const (
	OutputPaste     = "paste"     // 写剪贴板 + 模拟粘贴到当前窗口（粘不上时留在剪贴板）
	OutputClipboard = "clipboard" // 只写剪贴板
	OutputHistory   = "history"   // 只记历史
)

// Output 把文字送进剪贴板、模拟粘贴到当前拿焦点的窗口。和 dictate 一样借系统里已有的命令行工具：
//
//	剪贴板  Wayland：wl-copy；X11：xclip → xsel
//	粘贴    Wayland：ydotool（走 /dev/uinput，要 ydotoold 在跑）→ wtype（要合成器支持虚拟键盘协议，GNOME 不支持）
//	        X11：xdotool → ydotool → wtype
//
// Wayland 下不用 xdotool：它只打得进 XWayland 窗口，还会让 GNOME 反复弹「允许远程交互」授权框。
// 粘贴后不还原旧剪贴板：识别结果一直留在剪贴板里，没粘上时按 Ctrl+V 就行。
type Output struct {
	Wayland bool
	// LookPath、Run 换成假的就能在测试里不碰真实剪贴板和按键。
	LookPath func(string) (string, error)
	Run      func(ctx context.Context, name string, args []string, stdin string) error
}

// SystemOutput 按当前会话（有没有 WAYLAND_DISPLAY）选工具。
func SystemOutput() Output {
	return Output{Wayland: os.Getenv("WAYLAND_DISPLAY") != "", LookPath: exec.LookPath, Run: runTool}
}

func runTool(ctx context.Context, name string, args []string, stdin string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	// wl-copy / xclip 会留一个子进程在后台提供剪贴板内容，它继承了 stderr 的管道：前台进程退出后
	// 最多再等 WaitDelay 就不等管道了（这种情况 Run 报 ErrWaitDelay，不算失败）。
	cmd.WaitDelay = 300 * time.Millisecond
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%w：%s", err, firstLine(msg))
		}
		return err
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len([]rune(s)) > 160 {
		s = string([]rune(s)[:160]) + "…"
	}
	return s
}

type tool struct {
	name string
	args []string
}

func (o Output) clipboardTools() []tool {
	if o.Wayland {
		return []tool{{"wl-copy", nil}}
	}
	return []tool{{"xclip", []string{"-selection", "clipboard"}}, {"xsel", []string{"--clipboard", "--input"}}}
}

func (o Output) pasteTools() []tool {
	ydotool := tool{"ydotool", []string{"key", "29:1", "47:1", "47:0", "29:0"}} // 左 Ctrl + V
	wtype := tool{"wtype", []string{"-M", "ctrl", "v", "-m", "ctrl"}}
	if o.Wayland {
		return []tool{ydotool, wtype}
	}
	return []tool{{"xdotool", []string{"key", "--clearmodifiers", "ctrl+v"}}, ydotool, wtype}
}

func (o Output) available(ts []tool) []string {
	var out []string
	for _, t := range ts {
		if _, err := o.LookPath(t.name); err == nil {
			out = append(out, t.name)
		}
	}
	return out
}

// OutputTools 是界面上显示的工具情况。
type OutputTools struct {
	Session   string   `json:"session"`   // wayland / x11
	Clipboard []string `json:"clipboard"` // 找到的剪贴板工具
	Paste     []string `json:"paste"`     // 找到的粘贴工具
	Hint      string   `json:"hint,omitempty"`
}

// Tools 报告找到了哪些工具，缺的给出装什么的提示。
func (o Output) Tools() OutputTools {
	t := OutputTools{Session: "x11", Clipboard: o.available(o.clipboardTools()), Paste: o.available(o.pasteTools())}
	if o.Wayland {
		t.Session = "wayland"
	}
	switch {
	case len(t.Clipboard) == 0 && o.Wayland:
		t.Hint = "没找到 wl-copy：请安装 wl-clipboard，否则文字只能记进历史"
	case len(t.Clipboard) == 0:
		t.Hint = "没找到 xclip / xsel：请安装其中一个，否则文字只能记进历史"
	case len(t.Paste) == 0 && o.Wayland:
		t.Hint = "没找到 ydotool / wtype：只能复制到剪贴板，自己按 Ctrl+V。推荐装 ydotool 并运行 ydotoold（GNOME 上 wtype 不可用）"
	case len(t.Paste) == 0:
		t.Hint = "没找到 xdotool：只能复制到剪贴板，自己按 Ctrl+V"
	}
	return t
}

const toolTimeout = 5 * time.Second

// Copy 写剪贴板，返回用的工具。
func (o Output) Copy(ctx context.Context, text string) (string, error) {
	var errs []string
	for _, t := range o.clipboardTools() {
		if _, err := o.LookPath(t.name); err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, toolTimeout)
		err := o.Run(cctx, t.name, t.args, text)
		cancel()
		if err == nil {
			return t.name, nil
		}
		errs = append(errs, t.name+"："+err.Error())
	}
	if len(errs) == 0 {
		return "", errors.New(o.Tools().Hint)
	}
	return "", errors.New("写剪贴板失败（" + strings.Join(errs, "；") + "）")
}

// Paste 模拟按 Ctrl+V，返回用的工具。都不可用时返回的错误说明原因。
func (o Output) Paste(ctx context.Context) (string, error) {
	var errs []string
	for _, t := range o.pasteTools() {
		if _, err := o.LookPath(t.name); err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, toolTimeout)
		err := o.Run(cctx, t.name, t.args, "")
		cancel()
		if err == nil {
			return t.name, nil
		}
		errs = append(errs, t.name+"："+err.Error())
	}
	if len(errs) == 0 {
		if o.Wayland {
			return "", errors.New("没找到 ydotool / wtype")
		}
		return "", errors.New("没找到 xdotool / ydotool / wtype")
	}
	return "", errors.New(strings.Join(errs, "；"))
}

// Delivery 是一次送出的结果。
type Delivery struct {
	Summary string // 给人看：已粘贴 / 已复制 / 只记历史……
	Warning bool   // 没完全按设置做到（比如粘贴不了，只复制了）
}

// Deliver 按 mode 送出文字。剪贴板都写不进时返回错误（文字仍会记进历史）。
func (o Output) Deliver(ctx context.Context, text, mode string) (Delivery, error) {
	if mode == OutputHistory {
		return Delivery{Summary: "只记进历史"}, nil
	}
	if _, err := o.Copy(ctx, text); err != nil {
		return Delivery{}, err
	}
	if mode == OutputClipboard {
		return Delivery{Summary: "已复制到剪贴板"}, nil
	}
	// 给剪贴板服务进程一点时间接手，再按粘贴键。
	select {
	case <-time.After(80 * time.Millisecond):
	case <-ctx.Done():
		return Delivery{}, ctx.Err()
	}
	t, err := o.Paste(ctx)
	if err != nil {
		return Delivery{Summary: "已复制到剪贴板，没能自动粘贴（" + err.Error() + "），请按 Ctrl+V", Warning: true}, nil
	}
	return Delivery{Summary: "已粘贴（" + t + "）"}, nil
}
