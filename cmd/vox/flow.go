package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// vox id     打印本机的设备编号，交给管服务的人加进名单
// vox flow   在一个会话里给出或收下一份内容，给脚本和排查用
//
//	vox flow -at 'wss://主机/v1/node#编号' -session game-1 -want captions -lang en
//	vox flow -at … -session game-1 -give captions < 字幕.jsonl
//	vox flow -at … -session game-1 -give captions -send-voice -pay service < 录音.pcm    服务代译，交出原声
//
// 标准输入输出：captions 每行一个 contract.Caption，text 每行一段，voice 是单声道 PCM16，image 是一张 PNG。
func subcommand(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "id":
		return true, cmdID(args[1:])
	case "flow":
		return true, cmdFlow(args[1:])
	}
	return false, nil
}

func identityFlag(fs *flag.FlagSet) *string {
	return fs.String("identity", "", "设备身份文件；缺省 $XDG_CONFIG_HOME/vox/identity，不存在就生成")
}

func loadIdentity(path string) (*stream.Identity, error) {
	if path == "" {
		p, err := stream.DefaultIdentityPath()
		if err != nil {
			return nil, err
		}
		path = p
	}
	return stream.LoadOrCreateIdentity(path)
}

func cmdID(args []string) error {
	fs := flag.NewFlagSet("vox id", flag.ContinueOnError)
	ip := identityFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	id, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	fmt.Println(id.ID())
	return nil
}

const flowTrack = "stdin"

var flowKinds = map[string]routing.Content{"captions": routing.Captions, "text": routing.Text, "voice": routing.Voice, "image": routing.Image}

type flowCommand struct {
	s       *exchange.Session
	info    routing.Info
	rate    int
	voice   bool
	pay     string
	waitFor int
	from    string
	people  map[string]string
}

func cmdFlow(args []string) error {
	fs := flag.NewFlagSet("vox flow", flag.ContinueOnError)
	ip := identityFlag(fs)
	at := fs.String("at", "", "服务地址 wss://主机/v1/node#编号")
	session := fs.String("session", "", "会话名")
	give := fs.String("give", "", "给出标准输入：captions、text、voice 或 image")
	want := fs.String("want", "", "收下内容写到标准输出，类型同 -give")
	lang := fs.String("lang", "", "内容的语言；-want 时不写就收对方现有的")
	c := flowCommand{people: map[string]string{}}
	fs.StringVar(&c.from, "from", "", "-want 时只收这个人的（名字或设备编号），缺省收第一个有的")
	fs.IntVar(&c.waitFor, "wait-for", 1, "-give 时等几个人接好再开始")
	fs.IntVar(&c.rate, "rate", 16000, "声音的采样率")
	fs.BoolVar(&c.voice, "send-voice", false, "同意交出原声：给 voice，或服务代译时")
	fs.StringVar(&c.pay, "pay", "", "服务代译时同意的付费方：service 或 delegated")
	direct := fs.Bool("direct", false, "愿意直连，对方会看到本机的网络地址")
	var ice []string
	fs.Func("ice-server", "直连用的 STUN 地址，可重复", func(v string) error { ice = append(ice, v); return nil })
	cfg := fs.String("config", "", "仅 -pay delegated：本机签发短期令牌用的租户配置")
	tenant := fs.String("tenant", "local", "仅 -pay delegated：配置中的租户")
	model := fs.String("profile", "", "仅 -pay delegated：本机用来签令牌的模型")
	if err := fs.Parse(args); err != nil {
		return err
	}
	kind, ok := flowKinds[*give+*want]
	if fs.NArg() != 0 || !ok || *give != "" && *want != "" || *session == "" || c.waitFor < 1 {
		return errors.New("用法：vox flow -at 地址 -session 会话 (-give 类型 | -want 类型) [-lang 语言]")
	}
	if *give == "voice" && !c.voice {
		return errors.New("给出声音需要 -send-voice")
	}
	c.info = routing.Info{Kind: kind, Language: strings.ToLower(*lang)}
	address, err := exchange.ParseAddress(*at)
	if err != nil {
		return err
	}
	id, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	o := exchange.Options{Identity: id, Dial: func(ctx context.Context) (stream.Conn, error) { return streamws.Dial(ctx, address.URL) }}
	if *direct {
		o.Direct = &streamrtc.Config{}
		for _, u := range ice {
			o.Direct.ICEServers = append(o.Direct.ICEServers, webrtc.ICEServer{URLs: []string{u}})
		}
	}
	if c.pay == string(routing.Delegated) {
		e, own, err := ownModel(*cfg, *tenant, *model)
		if err != nil {
			return err
		}
		defer e.Shutdown(context.Background())
		o.Delegate = own
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	credential, _ := json.Marshal(map[string]string{"session": *session})
	if o.Token, err = exchange.Enter(ctx, o.Dial, id, address.Server, credential); err != nil {
		if errors.Is(err, node.ErrDenied) {
			return fmt.Errorf("服务没有让这台设备进入，请把编号加进名单：%s", id.ID())
		}
		return err
	}
	if c.s, err = exchange.Join(ctx, o); err != nil {
		return err
	}
	defer c.s.Close()
	fmt.Fprintln(os.Stderr, "已进入会话")
	if *give != "" {
		return c.give(ctx)
	}
	return c.want(ctx)
}

func ownModel(path, tenant, model string) (*engine.Engine, engine.ProfileBinding, error) {
	var none engine.ProfileBinding
	if path == "" || model == "" {
		return nil, none, errors.New("-pay delegated 需要本机的 -config 和 -profile")
	}
	configs, _, err := loadConfig(path)
	if err != nil {
		return nil, none, errors.New("本机租户配置读取失败")
	}
	e := engine.New(nil)
	for _, tc := range configs {
		if tc.ID != tenant {
			continue
		}
		if t, err := e.AddTenant(tc); err == nil {
			if own, ok := t.BindProfile(model); ok {
				return e, own, nil
			}
		}
	}
	e.Shutdown(context.Background())
	return nil, none, errors.New("本机配置里没有能用的授权模型")
}

func (c *flowCommand) agrees(e exchange.Event) bool {
	if p := e.Process; p != nil {
		return c.voice && c.pay == string(p.Payment) && p.Input.Kind == routing.Voice
	}
	// 说好交原声给服务代译，就不能把原声当成别的给出去。
	return c.pay == "" && (e.Want.Info.Kind == routing.Voice) == c.voice
}

func (c *flowCommand) give(ctx context.Context) error {
	if err := c.s.Have(ctx, exchange.Have{Track: flowTrack, Info: []routing.Info{c.info}}); err != nil {
		return err
	}
	ready := map[string]bool{}
	var finished chan error
	events, lost := c.listen(ctx)
	for {
		select {
		case err := <-lost:
			return err
		case err := <-finished:
			return err
		case e := <-events:
			c.meet(e)
			switch e.Kind {
			case exchange.Wanted:
				rate := 0
				if e.Process != nil || e.Want.Info.Kind == routing.Voice {
					rate = c.rate
				}
				if !c.agrees(e) || c.s.Give(e.ID, exchange.Source{Rate: rate}) != nil {
					fmt.Fprintf(os.Stderr, "没有给 %s：和 -send-voice、-pay 或 -rate 不符（服务要求 %s）\n", c.people[e.Peer], requirement(e))
					if err := c.s.Drop(ctx, e.ID); err != nil {
						return err
					}
				}
			case exchange.Started:
				ready[e.ID] = true
				fmt.Fprintf(os.Stderr, "%s 已接好，%s\n", c.people[e.Peer], e.Why)
				if finished == nil && len(ready) >= c.waitFor {
					finished = make(chan error, 1)
					go func() { finished <- c.pump(ctx, e.Out) }()
				}
			case exchange.Ended:
				if ready[e.ID] && e.Reason != exchange.Finished {
					fmt.Fprintf(os.Stderr, "%s 已停：%s\n", c.people[e.Peer], e.Reason)
				} else if e.Reason == exchange.Unreachable {
					fmt.Fprintf(os.Stderr, "%s 没有接上：%s\n", c.people[e.Peer], e.Reason)
				}
				delete(ready, e.ID)
			}
		}
	}
}

func (c *flowCommand) meet(e exchange.Event) {
	if e.Kind == exchange.Present {
		for _, p := range e.Peers {
			c.people[p.ID] = p.Name
		}
	}
}

func requirement(e exchange.Event) string {
	if p := e.Process; p != nil {
		return fmt.Sprintf("%d Hz 原声，模型 %s，付费 %s", e.Rate, p.Model, p.Payment)
	}
	return "原样"
}

// pump 把标准输入写完，等对方都收完。
func (c *flowCommand) pump(ctx context.Context, out *exchange.Out) error {
	n := 0
	send := func(f contract.Frame) error {
		n++
		return out.Send(ctx, f)
	}
	var err error
	switch out.Info().Kind {
	case routing.Voice:
		err = readPCM(os.Stdin, c.rate, send)
	case routing.Image:
		var b []byte
		if b, err = io.ReadAll(io.LimitReader(os.Stdin, stream.MaxMessage+1)); err == nil {
			err = send(contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: b})
		}
	default:
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(nil, stream.MaxMessage)
		for err == nil && sc.Scan() {
			codec := contract.CodecText
			if out.Info().Kind == routing.Captions {
				codec = contract.CodecCaption
			}
			if len(sc.Bytes()) != 0 {
				err = send(contract.Frame{Kind: contract.KindText, Codec: codec, Data: []byte(sc.Text())})
			}
		}
		if err == nil {
			err = sc.Err()
		}
	}
	if err == nil && n == 0 {
		err = errors.New("标准输入没有内容")
	}
	if err != nil {
		// 先看是不是服务那边先停了，它的原因更有用。
		if _, cause := out.Result(); cause != nil {
			return cause
		}
		return err
	}
	_, err = out.End(ctx)
	return err
}

func readPCM(in io.Reader, rate int, send func(contract.Frame) error) error {
	for first := true; ; first = false {
		buf := make([]byte, max(2, rate/25*2))
		n, err := io.ReadFull(in, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n%2 != 0 {
			return errors.New("录音末尾不足一个 PCM16 采样")
		}
		if first && n >= 12 && string(buf[:4]) == "RIFF" && string(buf[8:12]) == "WAVE" {
			return errors.New("请传入无文件头的 PCM16 数据")
		}
		if n > 0 {
			if err := send(contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: buf[:n]}); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}

func (c *flowCommand) want(ctx context.Context) error {
	events, lost := c.listen(ctx)
	asked := ""
	for {
		select {
		case err := <-lost:
			return err
		case e := <-events:
			c.meet(e)
			switch e.Kind {
			case exchange.Present:
				for _, p := range e.Peers {
					if asked != "" || c.from != "" && c.from != p.Name && c.from != p.ID {
						continue
					}
					for _, h := range p.Have {
						for _, i := range h.Info {
							if asked == "" && i.Kind == c.info.Kind && (i.Language == "" || c.info.Language == "" || i.Language == c.info.Language) {
								if c.info.Language == "" {
									c.info.Language = i.Language
								}
								var err error
								if asked, err = c.s.Want(ctx, exchange.Want{From: p.ID, Track: h.Track, Info: c.info}); err != nil {
									return err
								}
							}
						}
					}
				}
			case exchange.Wanted:
				if err := c.s.Drop(ctx, e.ID); err != nil {
					return err
				}
			case exchange.Started:
				fmt.Fprintf(os.Stderr, "开始接收 %s\n", c.people[e.Peer])
				return c.save(ctx, e.In)
			case exchange.Ended:
				if e.ID == asked {
					return fmt.Errorf("没有收到 %s 的内容：%s", c.people[e.Peer], e.Reason)
				}
			}
		}
	}
}

func (c *flowCommand) save(ctx context.Context, in *exchange.In) error {
	for {
		f, err := in.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if c.info.Kind == routing.Captions || c.info.Kind == routing.Text {
			f.Data = append(f.Data, '\n')
		}
		if _, err := os.Stdout.Write(f.Data); err != nil {
			return err
		}
	}
}

func (c *flowCommand) listen(ctx context.Context) (<-chan exchange.Event, <-chan error) {
	events, lost := make(chan exchange.Event), make(chan error, 1)
	go func() {
		for {
			e, err := c.s.Recv(ctx)
			if err != nil {
				lost <- err
				return
			}
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, lost
}
