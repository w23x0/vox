module github.com/w23x0/Vox/app

go 1.27.4

require (
	github.com/jfreymuth/pulse v0.1.3
	github.com/w23x0/Vox v0.0.0
	github.com/wailsapp/wails/v3 v3.1.0
	github.com/zalando/go-keyring v0.2.8
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	github.com/danieljoos/wincred v1.2.3 // indirect
	github.com/ebitengine/purego v0.11.1 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/godbus/dbus/v5 v5.2.2 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/term v0.46.0 // indirect
)

// 内核就在上一级目录。App 单独成模块，是为了让内核（以及以后的中继服务器）
// 不必依赖 Wails / GTK / cgo：在仓库根 go build ./... 只编内核。
replace github.com/w23x0/Vox => ../
