// Command voxpipe 在命令行里跑一条翻译流水线，不开界面。用于排查音频问题和端到端验证。
//
//	voxpipe -list                                   # 列出正在发声的程序和麦克风
//	voxpipe -listen firefox -to zh                  # 听进来：抓 firefox 的声音，译音播到默认输出
//	voxpipe -speak -mic <设备ID> -to en             # 说出去：麦克风 → 虚拟麦克风
//
// 密钥从环境变量 DASHSCOPE_API_KEY 读取（桌面 App 用系统钥匙串，这里只为开发方便）。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/engine"
)

func main() {
	list := flag.Bool("list", false, "列出程序与麦克风后退出")
	listen := flag.String("listen", "", "听进来：要抓的程序 ID（见 -list）")
	speak := flag.Bool("speak", false, "说出去：麦克风 → 虚拟麦克风")
	mic := flag.String("mic", "", "说出去用的麦克风设备 ID，空 = 系统默认")
	out := flag.String("out", "", "听进来的译音输出设备，空 = 系统默认")
	from := flag.String("from", "auto", "源语种")
	to := flag.String("to", "zh", "目标语种")
	dur := flag.Duration("dur", 0, "运行多久后自动停止，0 = 直到 Ctrl+C")
	flag.Parse()

	if err := run(*list, *listen, *speak, *mic, *out, *from, *to, *dur); err != nil {
		fmt.Fprintln(os.Stderr, "voxpipe:", err)
		os.Exit(1)
	}
}

func run(list bool, listen string, speak bool, mic, out, from, to string, dur time.Duration) error {
	sys, err := audio.Open()
	if err != nil {
		return err
	}
	defer sys.Close()

	if list {
		progs, err := sys.Programs()
		if err != nil {
			return err
		}
		fmt.Println("程序：")
		for _, p := range progs {
			fmt.Printf("  %-20s %s — %s\n", p.ID, p.Name, p.Detail)
		}
		mics, err := sys.Microphones()
		if err != nil {
			return err
		}
		fmt.Println("麦克风：")
		for _, m := range mics {
			fmt.Printf("  %s  %s\n", m.ID, m.Name)
		}
		return nil
	}

	cfg := pipeline.Config{Source: from, Target: to}
	switch {
	case listen != "" && !speak:
		cfg.Kind, cfg.Program, cfg.Output = pipeline.Listen, listen, out
	case speak && listen == "":
		cfg.Kind, cfg.Mic = pipeline.Speak, mic
	default:
		return fmt.Errorf("需要 -listen <程序> 或 -speak 二选一")
	}

	key := os.Getenv("DASHSCOPE_API_KEY")
	if key == "" {
		return fmt.Errorf("DASHSCOPE_API_KEY 未设置")
	}
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	t, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: pipeline.Profiles(key)})
	if err != nil {
		return err
	}

	start := time.Now()
	stamp := func() string { return fmt.Sprintf("%6.2fs", time.Since(start).Seconds()) }
	p, err := pipeline.Start(sys, t, cfg, pipeline.Callbacks{
		Status: func(s pipeline.Status) { fmt.Printf("%s [状态] %s %s\n", stamp(), s.State, s.Detail) },
		Caption: func(c pipeline.Caption) {
			if c.Final { // 中间快照太多，命令行只打最终结果
				fmt.Printf("%s [%s] %s\n", stamp(), c.Role, c.Text)
			}
		},
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var timeout <-chan time.Time
	if dur > 0 {
		timeout = time.After(dur)
	}
	select {
	case <-ctx.Done():
	case <-timeout:
	case <-p.Done():
	}
	p.Stop()
	return nil
}
