module github.com/w23x0/Vox/app/shell

go 1.27.4

require (
	github.com/godbus/dbus/v5 v5.2.2
	github.com/w23x0/Vox/app v0.0.0
	github.com/wailsapp/wails/v3 v3.1.0
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	github.com/ebitengine/purego v0.11.1 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/jfreymuth/pulse v0.1.3 // indirect
	github.com/w23x0/Vox v0.0.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/term v0.46.0 // indirect
)

// 桌面外壳单独成模块：Wails 要 cgo + GTK3 / WebKitGTK，隔离在这里，
// app/ 和仓库根的 go vet / go test 仍是纯 Go、不需要这些开发包。
replace (
	github.com/w23x0/Vox => ../../
	github.com/w23x0/Vox/app => ../
)
