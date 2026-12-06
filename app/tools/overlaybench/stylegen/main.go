// Command stylegen 把每个字幕预设写成一份完整样式 JSON（默认外观 + 预设的显示行为），给 vox-app -caption-style 用。
package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"

	"github.com/w23x0/Vox/app/captionstyle"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("用法：stylegen <输出目录>")
	}
	dir := os.Args[1]
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	for _, p := range captionstyle.Presets() {
		b, err := json.MarshalIndent(captionstyle.Default().WithPreset(p.ID).Normalize(), "", "  ")
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p.ID+".json"), b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
}
