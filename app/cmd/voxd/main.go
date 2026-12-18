//go:build linux

// Command voxd 是没有界面的 Vox 桌面程序：常驻在后台，负责语音输入和插件。
//
// 不带参数时常驻，直到 Ctrl+C 或 voxd quit。带命令时请常驻的那个进程去做，然后退出。
// 桌面能力都在 app/desktop，这里只有启动、退出和命令行的读写。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/w23x0/Vox/app/desktop"
)

const usage = `用法：voxd              常驻，按热键说话，文字进当前窗口
      voxd 命令 [参数]  请常驻的 voxd 执行

  status                 现在的状态、热键、模型和最近一段结果
  models                 能做语音输入的模型
  key [渠道]             从标准输入读取密钥，缺省渠道 dashscope（阿里云百炼）
  set 名称=值 ...        改设置，例如 set model=dashscope/qwen-audio-3.1-asr-flash
  hotkey on|off          启用或停用全局热键，按键在桌面弹出的窗口里选
  record start|stop|cancel  不用热键录一段，结果只进剪贴板和历史
  retry                  重新识别保留的上一段录音（先 set keepAudio=true）
  history [搜索词]       最近 20 条，最新的在最下面
  doctor                 检查模型、麦克风、热键和粘贴工具，不录音
  test                   发 1 秒合成音给所选模型，会真的调用服务商
  autostart on|off       登录时自动启动
  call 方法 [JSON]       直接调用桌面服务，插件也从这里操作，见 docs/dev/plugins.md
  quit                   让常驻的 voxd 退出
`

func main() {
	args := slices.DeleteFunc(os.Args[1:], func(a string) bool { return a == desktop.BackgroundFlag })
	err := error(nil)
	if len(args) == 0 {
		err = serve()
	} else {
		err = command(args[0], args[1:], os.Stdin, os.Stdout)
	}
	if errors.Is(err, desktop.ErrNotRunning) {
		err = errors.New("没有在运行，先在另一个终端启动 voxd")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "voxd:", err)
		os.Exit(1)
	}
}

func serve() error {
	inst, err := desktop.Claim(desktop.RuntimeDir())
	if errors.Is(err, desktop.ErrRunning) {
		fmt.Println("voxd 已经在运行，用 voxd status 查看状态")
		return nil
	}
	if err != nil {
		return err
	}
	defer inst.Close()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	core, err := desktop.New(desktop.Options{Shell: "voxd", Exec: []string{exe}})
	if err != nil {
		return err
	}
	defer core.Close()
	ctx, quit := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer quit()
	core.OnEvent(inst.Emit)
	inst.Watching = core.SetWindowOpen
	core.Start()
	go inst.Serve(func(method string, params json.RawMessage) (any, error) {
		if method == "quit" {
			quit()
			return nil, nil
		}
		return core.Call(method, params)
	})
	fmt.Println("voxd 已启动，在另一个终端运行 voxd status 查看状态，Ctrl+C 退出")
	<-ctx.Done()
	return nil
}

func ask[T any](method string, params any) (T, error) {
	var out T
	err := desktop.Request(desktop.RuntimeDir(), method, params, &out)
	return out, err
}

func command(name string, args []string, in io.Reader, out io.Writer) error {
	// 参数个数不对时不猜，直接给用法。
	need := func(least, most int) error {
		if len(args) < least || len(args) > most {
			return fmt.Errorf("%s 的参数不对\n\n%s", name, usage)
		}
		return nil
	}
	onOff := func(method string) (desktop.State, error) {
		if err := need(1, 1); err != nil {
			return desktop.State{}, err
		}
		if args[0] != "on" && args[0] != "off" {
			return desktop.State{}, fmt.Errorf("%s 只能是 on 或 off", name)
		}
		return ask[desktop.State](method, map[string]bool{"enabled": args[0] == "on"})
	}
	switch name {
	case "help", "-h", "-help", "--help":
		fmt.Fprint(out, usage)
		return nil
	case "status":
		if err := need(0, 0); err != nil {
			return err
		}
		st, err := ask[desktop.State]("state", nil)
		if err == nil {
			printStatus(out, st)
		}
		return err
	case "models":
		if err := need(0, 0); err != nil {
			return err
		}
		st, err := ask[desktop.State]("state", nil)
		if err == nil {
			printModels(out, st)
		}
		return err
	case "key":
		if err := need(0, 1); err != nil {
			return err
		}
		channel := "dashscope"
		if len(args) == 1 {
			channel = args[0]
		}
		// 密钥不放在参数里，免得留在 shell 历史和进程列表中。
		key, err := readSecret(in, out, channel)
		if err != nil {
			return err
		}
		if _, err := ask[desktop.State]("setKey", map[string]string{"id": channel, "key": key}); err != nil {
			return err
		}
		fmt.Fprintln(out, "已保存", channel, "的密钥")
		return nil
	case "set":
		if len(args) == 0 {
			return need(1, 1)
		}
		patch, err := settingsPatch(args)
		if err != nil {
			return err
		}
		st, err := ask[desktop.State]("updateSettings", patch)
		if err == nil {
			printSettings(out, st)
		}
		return err
	case "hotkey":
		if len(args) == 1 && args[0] == "on" {
			fmt.Fprintln(out, "如果桌面弹出窗口，请在里面选好按键")
		}
		st, err := onOff("setHotkey")
		if err == nil {
			printHotkey(out, st)
		}
		return err
	case "autostart":
		st, err := onOff("setAutostart")
		if err == nil {
			fmt.Fprintln(out, "登录时自动启动", map[bool]string{true: "已打开", false: "已关闭"}[st.Autostart.Enabled])
		}
		return err
	case "record":
		if err := need(1, 1); err != nil {
			return err
		}
		// 焦点这时在终端里，结果只进剪贴板和历史，不粘贴成一条命令。
		st, err := ask[desktop.DictationStatus]("record", map[string]string{"action": args[0]})
		if err == nil {
			printDictation(out, st)
		}
		return err
	case "retry":
		if err := need(0, 0); err != nil {
			return err
		}
		_, err := ask[desktop.DictationStatus]("retry", nil)
		if err == nil {
			fmt.Fprintln(out, "正在重新识别，结果会进剪贴板和历史")
		}
		return err
	case "history":
		page, err := ask[desktop.HistoryPage]("history", map[string]any{"query": strings.Join(args, " "), "limit": 20})
		if err == nil {
			printHistory(out, page)
		}
		return err
	case "doctor":
		if err := need(0, 0); err != nil {
			return err
		}
		d, err := ask[desktop.Diagnosis]("diagnose", nil)
		if err == nil {
			printDiagnosis(out, d)
		}
		return err
	case "test":
		if err := need(0, 0); err != nil {
			return err
		}
		d, err := ask[desktop.Diagnosis]("diagnose", nil)
		if err != nil {
			return err
		}
		if d.Target == "" {
			printDiagnosis(out, d)
			return errors.New("没有可以测试的识别模型")
		}
		r, err := ask[desktop.ModelTest]("testModel", map[string]string{"target": d.Target})
		if err != nil {
			return err
		}
		fmt.Fprintln(out, r.Message)
		if !r.OK {
			return errors.New("识别模型没有通过测试")
		}
		return nil
	case "call":
		if err := need(1, 2); err != nil {
			return err
		}
		params := json.RawMessage("{}")
		if len(args) == 2 {
			if !json.Valid([]byte(args[1])) {
				return errors.New("参数不是 JSON")
			}
			params = json.RawMessage(args[1])
		}
		v, err := ask[json.RawMessage](args[0], params)
		if err != nil {
			return err
		}
		e := json.NewEncoder(out)
		e.SetIndent("", "  ")
		e.SetEscapeHTML(false)
		return e.Encode(v)
	case "quit":
		if err := need(0, 0); err != nil {
			return err
		}
		_, err := ask[any]("quit", nil)
		return err
	}
	return fmt.Errorf("没有 %s 这个命令\n\n%s", name, usage)
}
