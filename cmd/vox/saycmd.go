package main

// 「A 说的话到 B 看到的字」的命令行（联调用；正式用法是桌面 App 的说话那一路）：
//
//	B：vox token issue -rights call,deliver -holder <A 的 ID>   签给 A（能把声音交给 B 调、能给 B 送字）
//	B：vox -addr 0.0.0.0:8787 -node -inbox                       收到的字打到标准输出
//	A：vox say -config a.json -profile r -deliver to.json "你好"  调一次，字回 A，同时推给 B
//
// to.json 是收字方列表：[{"url":"ws://B:8787/v1/node","token":"vt1.…"}]（字段见 drivers/node.ReceiverConfig）。
// 由谁调（A 自己、借来的中继、B 自己）按整段延迟选，见 engine/deliver.go；打印的 node 就是选中的那台。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/node"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/queue"
)

func cmdSay(args []string) error {
	fs := flag.NewFlagSet("vox say", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "租户配置 JSON（同 vox -config）；不给用内置 local")
	tenant := fs.String("tenant", "local", "用哪个租户")
	profile := fs.String("profile", "echo", "调哪个 profile（可以是路线）")
	deliver := fs.String("deliver", "", "收字方列表 JSON 文件")
	ip := identityFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(`用法：vox say [-config a.json] [-tenant local] -profile <profile> [-deliver to.json] "文本"`)
	}
	tenants, _, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	var recv []contract.Receiver
	if *deliver != "" {
		b, err := os.ReadFile(*deliver)
		if err != nil {
			return err
		}
		var rcs []node.ReceiverConfig
		if err := json.Unmarshal(b, &rcs); err != nil {
			return fmt.Errorf("-deliver：%w", err)
		}
		for _, rc := range rcs {
			if rc.Identity == "" {
				rc.Identity = *ip
			}
			r, err := node.NewReceiver(rc)
			if err != nil {
				return err
			}
			recv = append(recv, r)
		}
	}
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	var ten *engine.Tenant
	for _, tc := range tenants {
		t, err := eng.AddTenant(tc)
		if err != nil {
			return err
		}
		if t.ID() == *tenant {
			ten = t
		}
	}
	if ten == nil {
		return fmt.Errorf("没有租户 %q", *tenant)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := ten.Open(ctx, engine.OpenOptions{Profile: *profile, Mode: contract.Unary, Deliver: recv})
	if err != nil {
		return err
	}
	sub := s.Subscribe(queue.Reliable, 256, contract.KindText)
	s.Start()
	_ = s.Send(ctx, contract.Text(fs.Arg(0)))
	s.CloseInput()
	var text strings.Builder
	for f := range sub.C() {
		text.Write(f.Data)
	}
	<-s.Done()
	if err := s.Err(); err != nil {
		return err
	}
	info := s.Info()
	fmt.Println(text.String())
	out := map[string]any{"profile": info.Profile, "via": info.Via, "node": info.Node, "deliver": info.Deliver}
	if info.Legs != nil {
		out["legs"] = info.Legs
	}
	if info.Node == "" && len(recv) > 0 {
		// 本机调：本机推，等推完（会话结束后最多 engine 的宽限期）。
		deadline := time.Now().Add(15 * time.Second)
		for {
			d := s.Deliveries()
			if len(d) == len(recv) || time.Now().After(deadline) {
				res := map[string]string{}
				for k, v := range d {
					res[k] = "ok"
					if v != nil {
						res[k] = v.Error()
					}
				}
				out["delivered"] = res
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return json.NewEncoder(os.Stderr).Encode(out)
}

// printInbox 把别的机器推来的字逐路打到标准输出：一路结束时打一行（谁的字、经哪台、内容）。
func printInbox(log *slog.Logger) nodegw.Inbox {
	var mu sync.Mutex
	return func(in nodegw.Inbound) (func(contract.Frame) error, func(error)) {
		var sb strings.Builder
		return func(f contract.Frame) error {
				if f.Kind == contract.KindText {
					sb.Write(f.Data)
				}
				return nil
			}, func(err error) {
				mu.Lock()
				defer mu.Unlock()
				_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"from": in.From, "via": in.Via, "text": sb.String()})
				if err != nil {
					log.Warn("deliver", "from", in.From, "via", in.Via, "err", err)
				}
			}
	}
}
