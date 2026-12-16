// Command voxpipe 在命令行里跑一条翻译流水线，不开界面。用于排查音频问题和端到端验证。
//
//	voxpipe -list                                   # 列出正在发声的程序和麦克风
//	voxpipe -listen firefox -to zh                  # 程序声音：抓 firefox 的声音，声音输出播到默认输出
//	voxpipe -speak -mic <设备ID> -to en             # 麦克风：麦克风 → 虚拟麦克风
//	voxpipe -listen firefox -record cap.jsonl       # 同时把字幕快照录成 jsonl（格式见 app/captionfeed）
//
//	# 文件输入：不碰音频设备，把音频文件按真实节奏喂给模型，录字幕快照给观看平台回放。
//	# 每个 -file 是一路（可加 "路名:" 前缀，默认 listen）；speak 路译成 -speak-to。需要 ffmpeg 解码。
//	voxpipe -file listen:a.ogg -file speak:b.ogg -to zh -speak-to en -record talk.jsonl -tts
//
// 渠道按各自协议读取环境变量。文件模式沿用 DASHSCOPE_API_KEY。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

func main() {
	list := flag.Bool("list", false, "列出程序与麦克风后退出")
	listen := flag.String("listen", "", "程序声音流水线：要抓的程序 ID（见 -list）")
	speak := flag.Bool("speak", false, "麦克风流水线：麦克风 → 虚拟麦克风")
	mic := flag.String("mic", "", "麦克风流水线用的麦克风设备 ID，空 = 系统默认")
	out := flag.String("out", "", "程序声音流水线的声音输出设备，空 = 系统默认")
	from := flag.String("from", "auto", "源语种")
	to := flag.String("to", "zh", "目标语种")
	dur := flag.Duration("dur", 0, "运行多久后自动停止，0 = 直到 Ctrl+C")
	record := flag.String("record", "", "把字幕快照带时间戳录到这个 jsonl 文件（开发用）")
	var files fileList
	flag.Var(&files, "file", "文件输入：[路名:]音频文件，可重复；给了就不碰音频设备")
	speakTo := flag.String("speak-to", "en", "文件输入里 speak 路的目标语种")
	model := flag.String("model", "qwen3.8-livetranslate-flash-realtime", "文件输入用的模型（3.8 只能自动识别源语种）")
	profile := flag.String("profile", "", "设备模式用的模型（profile 名，如 dashscope/qwen3.8-livetranslate-flash-realtime），空 = 按语种自动选")
	tts := flag.Bool("tts", false, "文件输入：同时把声音输出按到达时刻录成 <录制名>.<路名>.tts.wav")
	flag.Parse()
	specifies := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { specifies[f.Name] = true })

	var err error
	switch {
	case len(files) > 0 && (*profile != "" || *listen != "" || *speak || *list || *mic != "" || *out != "" || *dur != 0):
		err = errors.New("-file 不与设备参数或 -dur 混用，文件模型用 -model 指定")
	case len(files) == 0 && (specifies["model"] || specifies["speak-to"] || *tts):
		err = errors.New("-model、-speak-to 和 -tts 只用于 -file，设备模型用 -profile 指定")
	case *speak && *out != "" || *listen != "" && *mic != "":
		err = errors.New("-mic 只用于 -speak，-out 只用于 -listen")
	case len(files) > 0:
		err = runFiles(parseInputs(files, *to, *speakTo), *model, *from, *record, *tts)
	default:
		err = run(*list, *listen, *speak, *mic, *out, *from, *to, *profile, *dur, *record)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "voxpipe:", err)
		os.Exit(1)
	}
}

func run(list bool, listen string, speak bool, mic, out, from, to, profile string, dur time.Duration, record string) (result error) {
	if !list {
		if (listen != "") == speak {
			return errors.New("需要 -listen <程序> 或 -speak 二选一")
		}
		if strings.HasPrefix(listen, pipeline.PluginInputPrefix) || speak && strings.HasPrefix(mic, pipeline.PluginInputPrefix) {
			return errors.New("这里不支持插件输入")
		}
	}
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

	stream := "listen"
	input, playback := pipeline.Program(sys, listen), pipeline.Playback(sys, out)
	if speak {
		stream = "speak"
		input, playback = pipeline.Microphone(sys, mic), pipeline.VirtualMic(sys)
	}

	// 用内置渠道（官方地址）：不填密钥时各家 driver 自己读环境变量（DASHSCOPE_API_KEY 等），有几把就能用几家的模型。
	profiles, entries := channel.Build(channel.Defaults(), nil)
	if len(profiles) == 0 {
		return fmt.Errorf("没有任何厂商的密钥（环境变量 DASHSCOPE_API_KEY 等）")
	}
	eng := engine.New(nil)
	defer eng.Shutdown(context.Background())
	t, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: profiles})
	if err != nil {
		return err
	}

	model, err := pipeline.Pick(pipeline.Models(t, entries), profile, from, to, true, pipeline.LanguageName)
	if err != nil {
		return err
	}
	var rec *captionfeed.Recorder
	if record != "" {
		h := captionfeed.Header{Streams: []captionfeed.Stream{{ID: stream, From: from, To: to}}}
		if rec, err = captionfeed.Create(record, h); err != nil {
			return err
		}
		defer func() { result = errors.Join(result, rec.Close()) }()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	start := time.Now()
	stamp := func() string { return fmt.Sprintf("%6.2fs", time.Since(start).Seconds()) }
	captions := pipeline.Captions("", func(c contract.Caption) {
		if rec != nil {
			rec.Record(stream, c)
		}
		if c.Final {
			fmt.Printf("%s [%s] %s\n", stamp(), c.Role, c.Text)
		}
	})
	p, err := pipeline.StartPlan(ctx, pipeline.Plan{
		Input:     input,
		Process:   pipeline.Translate(t, model.Name, from, to),
		Outputs:   []pipeline.Output{playback, captions},
		Reconnect: true,
		Status:    func(s pipeline.Status) { fmt.Printf("%s [状态] %s %s\n", stamp(), s.State, s.Detail) },
	})
	if err != nil {
		return err
	}
	if dur > 0 {
		timer := time.AfterFunc(dur, stop)
		defer timer.Stop()
	}
	if err := p.Wait(); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
