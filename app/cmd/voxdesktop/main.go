// Command voxdesktop 是 Electron 外壳的 Go 子进程：把桌面应用核心（app/desktop）经标准输入输出提供给 Electron 主进程。
// Wails 外壳在进程内直接用同一个核心，不需要它。
//
// 通信是一行一个 JSON，只在父子进程之间的管道上，不开任何网络端口：
//
//	Electron → voxdesktop  {"id":1,"method":"state","params":{}}
//	voxdesktop → Electron  {"id":1,"result":{...}}  或  {"id":1,"error":"..."}
//	                       {"event":"ready","tray":true,"show":false}  启动完成；show = 要不要开窗口
//	                       {"event":"running"}                         已有 Vox 常驻，已叫它开窗口；随后本进程退出
//	                       {"event":"activate"}                        别的进程请求开窗口
//	                       {"event":"tray","available":false}          托盘可用性变了
//	                       {"event":"core","name":"dictation","data":{...}}  核心推的事件（见 desktop.Core.OnEvent），
//	                                                                          Electron 更新托盘图标并转给界面
//
// 每个请求在自己的协程里处理（启用全局热键要等桌面的对话框，不能挡住别的调用），回复按 id 对应。
// 标准输入关闭（Electron 退出或崩溃）时停掉语音输入、放开单实例锁退出，不会留下孤儿进程。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/w23x0/Vox/app/desktop"
)

func main() {
	shell := flag.String("shell", "electron", "外壳名")
	execJSON := flag.String("exec", "", "开机自启要执行的命令，JSON 字符串数组")
	background := flag.Bool("background", false, "登录时自启：有托盘时不开窗口")
	flag.Parse()
	if err := run(*shell, *execJSON, *background); err != nil {
		fmt.Fprintln(os.Stderr, "voxdesktop:", err)
		os.Exit(1)
	}
}

type request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func run(shell, execJSON string, background bool) error {
	var argv []string
	if err := json.Unmarshal([]byte(execJSON), &argv); err != nil || len(argv) == 0 {
		return errors.New("-exec 需要非空的 JSON 字符串数组")
	}
	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		out.Encode(v)
	}

	inst, err := desktop.Claim(desktop.RuntimeDir())
	if errors.Is(err, desktop.ErrRunning) {
		send(map[string]string{"event": "running"})
		return nil
	}
	if err != nil {
		return err
	}
	defer inst.Close()

	core, err := desktop.New(desktop.Options{Shell: shell, Exec: argv})
	if err != nil {
		return err
	}
	defer core.Close()
	core.OnEvent(func(name string, data any) { send(map[string]any{"event": "core", "name": name, "data": data}) })
	core.Start()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer cancel()
	core.WatchTray(ctx, func(ok bool) { send(map[string]any{"event": "tray", "available": ok}) })
	send(map[string]any{"event": "ready", "tray": core.Tray(), "show": desktop.ShowAtStart(background, core.Tray())})

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-inst.Activations():
				send(map[string]string{"event": "activate"})
			}
		}
	}()

	go func() {
		defer cancel()
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(make([]byte, 64<<10), 1<<20)
		for in.Scan() {
			var r request
			if err := json.Unmarshal(in.Bytes(), &r); err != nil {
				send(map[string]string{"error": "请求不是 JSON：" + err.Error()})
				continue
			}
			go func() {
				res, err := core.Call(r.Method, r.Params)
				if err != nil {
					send(map[string]any{"id": r.ID, "error": err.Error()})
				} else {
					send(map[string]any{"id": r.ID, "result": res})
				}
			}()
		}
	}()
	<-ctx.Done()
	return nil
}
