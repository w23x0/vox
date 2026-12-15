// Command vox-wails 是 Vox 桌面客户端的 Wails v3 外壳（Linux 先做，GTK3 + WebKitGTK 4.1）。
// 桌面核心（app/desktop）在进程内，界面是 app/shell/frontend 的共用前端。
//
// 只管窗口和托盘：
//   - 启动先抢单实例锁（和 Electron 外壳共用），已有 Vox 常驻就叫它开窗口，自己退出；
//   - 有托盘：关窗只销毁窗口（释放 WebKit 进程的内存），进程留在托盘，托盘「打开 Vox」或再次启动时重建窗口；
//   - 没有托盘：关窗即退出；
//   - 带 --background（开机自启）且有托盘时启动不开窗口；
//   - 核心推的事件原样转给界面（事件名 "vox"），语音输入状态同时改托盘图标、提示文字和托盘菜单
//     （开始录音 / 结束并识别 / 取消，按状态启用，窗口关着也能用）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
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
	if method == "choosePlugin" {
		return application.Get().Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false).PromptForSingleSelection()
	}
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
	defer core.Close()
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
			Name: "main", Title: "Vox", Width: 560, Height: 680, MinWidth: 400, MinHeight: 420, URL: "/",
		})
		core.SetWindowOpen(true)
		w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
			mu.Lock()
			if win == w {
				win = nil
				core.SetWindowOpen(false)
			}
			mu.Unlock()
			if desktop.QuitOnClose(core.Tray()) {
				go app.Quit()
			}
		})
		win = w
	}

	icons := map[string][]byte{}
	for state, file := range map[string]string{"idle": "icon.png", "recording": "icon-rec.png", "transcribing": "icon-busy.png"} {
		b, err := frontend.Dist.ReadFile("dist/" + file)
		if err != nil {
			return err
		}
		icons[state] = b
	}
	menu := app.NewMenu()
	menu.Add("打开 Vox").OnClick(func(*application.Context) { open() })
	menu.AddSeparator()
	record := func(action string) {
		go func() {
			if _, err := core.Call("record", json.RawMessage(`{"action":"`+action+`","source":"tray"}`)); err != nil {
				fmt.Fprintln(os.Stderr, "vox-wails:", err)
			}
		}()
	}
	startItem := menu.Add(desktop.TrayStart).OnClick(func(*application.Context) { record("start") })
	stopItem := menu.Add(desktop.TrayStop).OnClick(func(*application.Context) { record("stop") }).SetEnabled(false)
	cancelItem := menu.Add(desktop.TrayCancel).OnClick(func(*application.Context) { record("cancel") }).SetEnabled(false)
	retryItem := menu.Add(desktop.TrayRetry).OnClick(func(*application.Context) {
		go func() {
			if _, err := core.Call("retry", json.RawMessage(`{"source":"tray"}`)); err != nil {
				fmt.Fprintln(os.Stderr, "vox-wails:", err) // 核心已经记进状态、窗口关着时发了通知
			}
		}()
	}).SetEnabled(false)
	menu.AddSeparator()
	operation := func(method, params string) func(*application.Context) {
		return func(*application.Context) {
			go func() {
				if _, err := core.Call(method, json.RawMessage(params)); err != nil {
					fmt.Fprintln(os.Stderr, "vox-wails:", err)
				}
			}()
		}
	}
	menu.Add("暂停对外发送").OnClick(operation("pauseSending", `{"paused":true}`))
	stopMic := menu.Add("关闭协作麦克风").OnClick(operation("collaborationMic", `{"enabled":false}`)).SetEnabled(false)
	stopLive := menu.Add("停止实时翻译").OnClick(operation("stopListening", "{}")).SetEnabled(false)
	menu.AddSeparator()
	menu.Add("退出").OnClick(func(*application.Context) { app.Quit() })
	tray := app.SystemTray.New()
	tray.SetIcon(icons["idle"])
	tray.SetTooltip("Vox")
	tray.SetMenu(menu)
	tray.OnClick(open)

	var trayMu sync.Mutex
	lastState, lastTip, lastRetry := "idle", "Vox", false
	setTray := func(st desktop.DictationStatus) {
		trayMu.Lock()
		defer trayMu.Unlock()
		if st.State != lastState || st.Retryable != lastRetry { // 电平更新很频繁，变了才动托盘
			if st.State != lastState {
				tray.SetIcon(icons[st.State])
			}
			lastState, lastRetry = st.State, st.Retryable
			m := desktop.TrayMenuFor(st)
			startItem.SetEnabled(m.Start)
			stopItem.SetEnabled(m.Stop)
			cancelItem.SetEnabled(m.Cancel)
			retryItem.SetEnabled(m.Retry)
		}
		if st.Tooltip != lastTip {
			lastTip = st.Tooltip
			tray.SetTooltip(st.Tooltip)
		}
	}
	// 悬浮窗独立于主窗口。换来源复用窗口，关窗不触碰任何输入或处理。
	var overlayMu sync.Mutex
	var overlay *application.WebviewWindow
	var current uint64
	setOverlay := func(state desktop.OverlayState) {
		overlayMu.Lock()
		current = state.Stream
		if current == 0 {
			old := overlay
			overlay = nil
			overlayMu.Unlock()
			if old != nil {
				old.Close()
			}
			return
		}
		if overlay != nil {
			overlayMu.Unlock()
			return
		}
		w := app.Window.NewWithOptions(application.WebviewWindowOptions{
			Title: "Vox 字幕", Width: 600, Height: 156, DisableResize: true,
			AlwaysOnTop: true, Frameless: true, URL: "/overlay.html",
		})
		overlay = w
		overlayMu.Unlock()
		w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
			overlayMu.Lock()
			if overlay == w {
				overlay = nil
				core.DismissOverlay(current)
			}
			overlayMu.Unlock()
		})
	}
	core.OnEvent(func(name string, data any) {
		if state, ok := data.(desktop.Workspace); ok {
			setOverlay(state.Overlay)
			trayMu.Lock()
			stopMic.SetEnabled(state.MicrophoneOn())
			trayMu.Unlock()
		}
		if state, ok := data.(desktop.Listening); ok {
			trayMu.Lock()
			stopLive.SetEnabled(state.Active)
			trayMu.Unlock()
		}
		app.Event.Emit("vox", map[string]any{"name": name, "data": data})
		if st, ok := data.(desktop.DictationStatus); ok {
			setTray(st)
		}
	})
	core.Start()
	setTray(core.State().Dictation) // 上次留下的录音：启动后托盘就能「重新识别上一段」

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		if desktop.ShowAtStart(background, core.Tray()) {
			open()
		}
		go func() {
			for range inst.Activations() {
				open()
			}
		}()
	})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		<-sig
		app.Quit()
	}()
	return app.Run()
}
