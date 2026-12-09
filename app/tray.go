package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 系统托盘图标：关掉主窗口后 App 留在后台（悬浮字幕、热键、本机接口照常），从这里叫回主窗口或退出。
// Linux 上走 StatusNotifierItem（D-Bus）：KDE Plasma 等自带托盘区的桌面能看到；GNOME 要装 AppIndicator 扩展。
// 没有托盘区时图标不显示（Wails 只记日志），这时再启动一次 App 也会把主窗口叫出来（单实例，见 main.go）。

func setupTray(app *application.App, showMain func()) {
	tray := app.SystemTray.New()
	tray.SetIcon(trayIcon())
	tray.SetTooltip("Vox")
	menu := app.NewMenu()
	menu.Add("打开主窗口").OnClick(func(*application.Context) { showMain() })
	menu.Add("退出").OnClick(func(*application.Context) { app.Quit() })
	tray.SetMenu(menu)
}

// trayIcon 画一个 64×64 的图标：蓝色圆底上一个白色的 V。仓库里还没有正式图标，先用代码画，不引入图片文件。
func trayIcon() []byte {
	const n = 64
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	bg := color.NRGBA{R: 0x25, G: 0x63, B: 0xeb, A: 0xff}
	fg := color.NRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	// V 的两笔：左上 → 底部中间 → 右上，按点到线段的距离描粗。
	segs := [][4]float64{{18, 18, 32, 47}, {46, 18, 32, 47}}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			if math.Hypot(px-n/2, py-n/2) > n/2-1 {
				continue // 圆外透明
			}
			c := bg
			for _, sg := range segs {
				if segDist(px, py, sg) < 4.5 {
					c = fg
				}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img) // 写进内存不会失败
	return buf.Bytes()
}

// segDist 是点 (px, py) 到线段 s（x1, y1, x2, y2）的距离。
func segDist(px, py float64, s [4]float64) float64 {
	dx, dy := s[2]-s[0], s[3]-s[1]
	t := ((px-s[0])*dx + (py-s[1])*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(px-(s[0]+t*dx), py-(s[1]+t*dy))
}
