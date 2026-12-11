// Command vox-app 是 Vox 的桌面 App：内核以 Go 库的形式进程内嵌入，自己负责采集、播放和界面。
package main

import (
	"embed"
	"encoding/json"
	"flag"
	"log"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/captionstyle"
	"github.com/w23x0/Vox/app/pipeline"
)

// 前端构建产物（frontend/dist）编进二进制，发布时只有一个文件。
//
//go:embed all:frontend/dist
var assets embed.FS

func main() {
	// 以下参数只为排查/演示：不点界面就跑起「程序声音」流水线，并能把声音输出导到临时设备（和 voxpipe 的同名参数一致）。
	listen := flag.String("listen", "", "启动后自动开始「程序声音」流水线，抓这个程序（程序 ID 见 voxpipe -list）")
	out := flag.String("out", "", "「程序声音」流水线的声音输出设备，空 = 系统默认")
	from := flag.String("from", "auto", "「程序声音」流水线的源语种")
	to := flag.String("to", "zh", "「程序声音」流水线的目标语种")
	overlay := flag.Bool("overlay", false, "本次运行强制打开悬浮字幕（不改保存的设置）")
	styleFile := flag.String("caption-style", "", "本次运行使用这份字幕样式 JSON（captionstyle.Style 格式，缺的字段取默认值；不改保存的设置）")
	record := flag.String("record", "", "开发用：把本次运行的字幕快照带时间戳录到这个 jsonl 文件（格式见 app/captionfeed，观看平台回放用）")
	replay := flag.String("replay", "", "开发用：启动后按录制里的时间把这个 jsonl 的字幕快照当成流水线输出推出去（发进字幕总线：悬浮窗、本机字幕页、插件都会收到），不需要音频和模型")
	ovStats := flag.Bool("overlay-stats", false, "开发用：悬浮窗每 5 秒把帧率、帧间隔、脚本耗时写进日志")
	replayLoop := flag.Bool("replay-loop", false, "开发用：-replay 放完后从头再放")
	flag.Parse()

	// 尽早读：GTK 初始化时会读走并清掉这两个环境变量（它要拿来激活自己的第一个窗口）。
	token := activationToken()

	svc := &VoxService{}
	if *record != "" {
		rec, err := captionfeed.Create(*record, captionfeed.Header{Note: "vox-app -record"})
		if err != nil {
			log.Fatalf("-record: %v", err)
		}
		svc.rec = rec
	}
	svc.ov.force = *overlay
	svc.ovStats = *ovStats
	if *styleFile != "" {
		st, err := loadStyle(*styleFile)
		if err != nil {
			log.Fatalf("-caption-style: %v", err)
		}
		svc.ov.style = &st
	}
	var mainWin *application.WebviewWindow
	// 只允许一个实例：用户再开一次多半是找不到窗口了，把已有窗口叫到前面就好；
	// 真开两个还会争同一个虚拟麦克风。第二个进程在 application.New 里就退出，不会走到连接音频服务器那一步。
	// Linux 上这把锁靠 session D-Bus；没有 session bus 时跳过它照常启动，而不是让 Wails 直接 FATAL。
	var single *application.SingleInstanceOptions
	if err := sessionBusError(); err != nil {
		log.Printf("没有可用的 session D-Bus，跳过单实例锁：%v", err)
	} else {
		single = &application.SingleInstanceOptions{
			UniqueID: "io.github.w23x0.vox",
			// 第二个实例把启动器给它的激活令牌转交过来，首实例拿它激活窗口（见 activation_linux.go）。
			AdditionalData: map[string]string{activationTokenKey: token},
			// 主窗口关掉后只是隐藏（见下），再启动一次也是这样把它叫回来。
			OnSecondInstanceLaunch: func(d application.SecondInstanceData) {
				if mainWin == nil {
					return
				}
				mainWin.UnMinimise()
				mainWin.Show()
				if t := d.AdditionalData[activationTokenKey]; t != "" {
					application.InvokeSync(func() { presentWithToken(mainWin.NativeWindow(), t) })
				} else {
					mainWin.Focus() // 没有令牌：Wayland 上多半会被合成器拒绝，只能尽力
				}
			},
		}
	}
	app := application.New(application.Options{
		Name:           "Vox",
		Description:    "实时语音翻译",
		Services:       []application.Service{application.NewService(svc)},
		Assets:         application.AssetOptions{Handler: application.AssetFileServerFS(assets)},
		SingleInstance: single,
	})
	svc.app = app

	mainWin = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "Vox",
		Width:            1000,
		Height:           720,
		MinWidth:         760,
		MinHeight:        520,
		BackgroundColour: application.NewRGB(250, 250, 250),
		URL:              "/",
	})
	// 关主窗口只是把它藏起来：进程、悬浮字幕、全局热键、本机接口照常工作。真正退出走托盘菜单「退出」
	// （或 Ctrl+C / SIGTERM）。退出时 Wails 也会走到这里，取消关闭不影响退出：它随后直接结束主循环。
	mainWin.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		mainWin.Hide()
		e.Cancel()
	})
	setupTray(app, func() {
		mainWin.UnMinimise()
		mainWin.Show()
		mainWin.Focus() // 没有激活令牌：Wayland 上抢焦点可能被合成器拒绝，窗口照样会出来
	})

	// 设置由后端存（settings.go）：应用启动后按设置打开悬浮字幕、重新绑定全局热键、拉起启用了的插件，不等主窗口。
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go svc.applySettings()
	})

	if *listen != "" {
		app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
			go func() {
				err := svc.Start(pipeline.Config{Kind: pipeline.Listen, Program: *listen, Output: *out, Source: *from, Target: *to, Captions: true, Audio: true})
				if err != nil {
					log.Printf("-listen %s: %v", *listen, err)
				}
			}()
		})
	}

	if *replay != "" {
		snaps, err := captionfeed.Load(*replay)
		if err != nil {
			log.Fatalf("-replay: %v", err)
		}
		svc.ov.speak = true
		app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
			go svc.replay(snaps, *replayLoop)
		})
	}

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

const activationTokenKey = "activationToken"

// activationToken 返回启动器交给本进程的激活令牌：Wayland 的 XDG_ACTIVATION_TOKEN，
// 或 X11 启动通知的 DESKTOP_STARTUP_ID。从终端直接运行时两者都没有。
func activationToken() string {
	if t := os.Getenv("XDG_ACTIVATION_TOKEN"); t != "" {
		return t
	}
	return os.Getenv("DESKTOP_STARTUP_ID")
}

// loadStyle 读一份样式 JSON：先填默认值再解码，文件里只写想改的字段即可。
func loadStyle(path string) (captionstyle.Style, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return captionstyle.Style{}, err
	}
	st := captionstyle.Default()
	err = json.Unmarshal(b, &st)
	return st, err
}
