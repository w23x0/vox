// Command vox-app 是 Vox 的桌面 App：内核以 Go 库的形式进程内嵌入，自己负责采集、播放和界面。
package main

import (
	"embed"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 前端构建产物（frontend/dist）编进二进制，发布时只有一个文件。
//
//go:embed all:frontend/dist
var assets embed.FS

func main() {
	svc := &VoxService{}
	app := application.New(application.Options{
		Name:        "Vox",
		Description: "实时语音翻译",
		Services:    []application.Service{application.NewService(svc)},
		Assets:      application.AssetOptions{Handler: application.AssetFileServerFS(assets)},
	})
	svc.app = app

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "Vox",
		Width:            1000,
		Height:           720,
		MinWidth:         760,
		MinHeight:        520,
		BackgroundColour: application.NewRGB(250, 250, 250),
		URL:              "/",
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
