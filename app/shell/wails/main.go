// Command vox-wails 是 Vox 桌面客户端的 Wails v3 外壳（Linux 先做，GTK3 + WebKitGTK 4.1）。
// 桌面核心（app/desktop）在进程内，界面是 app/shell/frontend 的共用前端。
//
// 只管窗口和托盘：
//   - 启动先抢单实例锁（和 Electron 外壳共用），已有 Vox 常驻就叫它开窗口，自己退出；
//   - 有托盘：关窗只销毁窗口（释放 WebKit 进程的内存），进程留在托盘，托盘「打开 Vox」或再次启动时重建窗口；
//   - 没有托盘：关窗即退出；
//   - 带 --background（开机自启）且有托盘时启动不开窗口。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/w23x0/Vox/app/desktop"
	"github.com/w23x0/Vox/app/shell/frontend"
)

// Bridge 绑定给界面：界面的每个调用都走 Call。"quit" 由外壳处理，其余交给核心。
type Bridge struct {
	core *desktop.Core
	quit func()
}

func (b *Bridge) Call(method string, params json.RawMessage) (any, error) {
	if method == "quit" {
		go b.quit()
		return nil, nil
	}
	return b.core.Call(method, params)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "vox-wails:", err)
		os.Exit(1)
	}
}

func run() error {
	background := slices.Contains(os.Args[1:], desktop.BackgroundFlag)
	inst, err := desktop.Claim(desktop.RuntimeDir())
	if errors.Is(err, desktop.ErrRunning) {
		fmt.Println("Vox 已经在运行，已打开它的窗口")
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
	core, err := desktop.New(desktop.Options{Shell: "wails", Exec: []string{exe}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	core.WatchTray(ctx, nil)

	var app *application.App
	bridge := &Bridge{core: core, quit: func() { app.Quit() }}
	app = application.New(application.Options{
		Name:        "Vox",
		Description: "Vox 桌面客户端",
		Services:    []application.Service{application.NewService(bridge)},
		Assets:      application.AssetOptions{Handler: application.BundledAssetFileServer(frontend.Dist)},
		Linux:       application.LinuxOptions{DisableQuitOnLastWindowClosed: true, ProgramName: "vox"},
	})

	var (
		mu  sync.Mutex
		win *application.WebviewWindow
	)
	open := func() {
		mu.Lock()
		defer mu.Unlock()
		if win != nil {
			win.Show()
			win.Focus()
			return
		}
		w := app.Window.NewWithOptions(application.WebviewWindowOptions{
			Name: "main", Title: "Vox", Width: 520, Height: 600, MinWidth: 380, MinHeight: 360, URL: "/",
		})
		w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
			mu.Lock()
			if win == w {
				win = nil
			}
			mu.Unlock()
			if desktop.QuitOnClose(core.Tray()) {
				go app.Quit()
			}
		})
		win = w
	}

	icon, err := frontend.Dist.ReadFile("dist/icon.png")
	if err != nil {
		return err
	}
	menu := app.NewMenu()
	menu.Add("打开 Vox").OnClick(func(*application.Context) { open() })
	menu.Add("退出").OnClick(func(*application.Context) { app.Quit() })
	tray := app.SystemTray.New()
	tray.SetIcon(icon)
	tray.SetTooltip("Vox")
	tray.SetMenu(menu)
	tray.OnClick(open)

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		if desktop.ShowAtStart(background, core.Tray()) {
			open()
		}
		go func() {
			for range inst.Activations() {
				open()
			}
		}()
		if os.Getenv("VOX_DESKTOP_E2E") == "1" {
			go e2e(func(js string) {
				mu.Lock()
				defer mu.Unlock()
				if win != nil {
					win.ExecJS(js)
				}
			})
		}
	})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		<-sig
		app.Quit()
	}()
	return app.Run()
}

// e2e 只给隔离测试（app/shell/test）用：VOX_DESKTOP_E2E=1 时从标准输入读「js <代码>」在窗口里执行，
// 测试借此点界面上真实的控件。正常运行不读标准输入。
func e2e(exec func(string)) {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		if js, ok := strings.CutPrefix(in.Text(), "js "); ok {
			exec(js)
		}
	}
}
