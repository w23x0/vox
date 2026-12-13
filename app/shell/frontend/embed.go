// Package frontend 把构建好的共用界面（dist/，由 `npm run build:frontend` 生成，不入库）嵌进 Wails 外壳。
// Electron 外壳直接从磁盘读同一个 dist/。
package frontend

import "embed"

//go:embed dist
var Dist embed.FS
