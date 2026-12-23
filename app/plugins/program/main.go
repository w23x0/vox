// voxprogram 给没有专门插件的软件用：用户选一个程序，它说的话翻成用户的语言，显示在屏幕上。
//
// 抓声音、翻译、显示都由 Vox 做，这里只说明要什么、用哪个模型、送到哪里。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"

	"github.com/w23x0/Vox/app/plugin"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err) // Vox 会把最后一行告诉用户
		os.Exit(1)
	}
}

func run() error {
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, plugin.MaxLine)
	for in.Scan() {
		var m plugin.Message
		if err := plugin.Decode(in.Bytes(), &m); err != nil {
			return err
		}
		if m.Op != "start" {
			continue // 接上、断开都由 Vox 处理，不用管
		}
		if err := out.Encode(plugin.Message{Op: "ready"}); err != nil {
			return err
		}
		// 不写语言，就是翻成用户自己的语言。
		want := plugin.Message{Op: "subscribe", ID: "captions", Model: m.Settings["model"]}
		if err := out.Encode(want); err != nil {
			return err
		}
	}
	return in.Err()
}
