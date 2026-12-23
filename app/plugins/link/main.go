// voxlink 把一个 Vox 服务接进来，在自己的进程里运行。谁在场、谁能要谁的由那个服务决定，
// 本机给不给、给什么由用户在 Vox 里选。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/stream"
)

func main() { _ = run(os.Stdin, os.Stdout) }

func run(input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in := make(chan plugin.Message)
	go func() {
		defer close(in)
		sc := bufio.NewScanner(input)
		sc.Buffer(nil, plugin.MaxLine)
		for sc.Scan() {
			var m plugin.Message
			if plugin.Decode(sc.Bytes(), &m) != nil {
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	first, ok := <-in
	if !ok || first.Op != "start" {
		return errors.New("缺少启动信息")
	}
	enc := json.NewEncoder(output)
	send := func(m plugin.Message) { _ = enc.Encode(m) }
	send(plugin.Message{Op: "ready"})

	fail := func(message string) error {
		value, _ := json.Marshal(panel{Phase: "error", Message: message})
		send(plugin.Message{Op: "view", ID: "people", Value: value})
		for range in {
		}
		return nil
	}
	path := filepath.Join(os.Getenv("VOX_CONFIG_DIR"), "identity") // 和这台设备上的 Vox 用同一个身份
	id, err := stream.LoadOrCreateIdentity(path)
	if err != nil {
		return fail("读不了设备身份文件 " + path)
	}
	address, err := exchange.ParseAddress(first.Settings["address"])
	if err != nil {
		return fail(err.Error())
	}
	return newLink(ctx, id, address, first, send).loop(in)
}
