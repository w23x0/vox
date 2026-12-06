// Command voxstream 是「流 + 凭证」的命令行，用来在本机多进程联调直连和经中继两条路。
//
//	voxstream id        [-identity 文件]                      打印本机身份（凭证绑定持有者时用）
//	voxstream relay     -listen 127.0.0.1:9100                 跑一个中继（/ws 收转发和订阅）
//	voxstream publish   -listen 127.0.0.1:9200 [-relay ws://…/ws] [-plain] [-every 1s]
//	voxstream subscribe -url ws://…/ws|http://…/rtc -token vt1.… [-key vk1.…] [-n 5]
//
// publish 在自己的内核里发布一个流，/ws 和 /rtc 供别人直连（/rtc 是 WebRTC 点对点），
// 给了 -relay 就同时把流转发到中继；每隔 -every 发一帧 "tick N"。它从标准输入读命令：
//
//	issue [-ttl 1h] [-rights subscribe] [-kinds text] [-holder 身份]   签一张凭证，打印 "token vt1.…"
//	revoke vt1.…                                                       撤销这张凭证并换密钥
//	rotate                                                             换密钥
//	say 文字                                                           发一帧文本
//	key                                                                打印当前流密钥（分享链接用）
//
// subscribe 打印收到的帧，结束时打印原因；被拒绝或被断开时退出码非零，原因形如
// "end: stream: 对端拒绝：…"，联调脚本据此判断。
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "id":
		err = cmdID(os.Args[2:])
	case "relay":
		err = cmdRelay(ctx, os.Args[2:])
	case "publish":
		err = cmdPublish(ctx, os.Args[2:])
	case "subscribe":
		err = cmdSubscribe(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Println("end:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: voxstream id|relay|publish|subscribe [flags]")
	os.Exit(2)
}

func identityFlag(fs *flag.FlagSet) *string {
	return fs.String("identity", "", "身份文件；缺省 ~/.config/vox/identity")
}

func loadIdentity(path string) (*stream.Identity, error) {
	if path == "" {
		var err error
		if path, err = stream.DefaultIdentityPath(); err != nil {
			return nil, err
		}
	}
	return stream.LoadOrCreateIdentity(path)
}

func cmdID(args []string) error {
	fs := flag.NewFlagSet("id", flag.ExitOnError)
	idPath := identityFlag(fs)
	fs.Parse(args)
	id, err := loadIdentity(*idPath)
	if err != nil {
		return err
	}
	fmt.Println(id.ID())
	return nil
}

// serve 在 listen 上提供 /ws 和 /rtc，返回实际监听地址。
func serve(ctx context.Context, h *stream.Host, listen string) (string, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.Handle("/ws", streamws.Handler(h, streamws.Options{}))
	mux.Handle("/rtc", streamrtc.Handler(h, streamrtc.Config{}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	context.AfterFunc(ctx, func() { srv.Close() })
	return ln.Addr().String(), nil
}

func cmdRelay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:9100", "监听地址")
	fs.Parse(args)
	h := stream.NewHost(stream.HostOptions{Relay: true})
	defer h.Close()
	at, err := serve(ctx, h, *listen)
	if err != nil {
		return err
	}
	fmt.Printf("relay ws://%s/ws\n", at)
	<-ctx.Done()
	return nil
}

func cmdPublish(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	idPath := identityFlag(fs)
	listen := fs.String("listen", "127.0.0.1:9200", "直连用的监听地址")
	relay := fs.String("relay", "", "同时转发到这个中继（ws://…/ws）")
	plain := fs.Bool("plain", false, "不加密")
	every := fs.Duration("every", time.Second, "发 tick 帧的间隔；0 不发")
	fs.Parse(args)
	owner, err := loadIdentity(*idPath)
	if err != nil {
		return err
	}
	h := stream.NewHost(stream.HostOptions{})
	defer h.Close()
	p, err := h.Publish(owner, stream.PublishOptions{Plain: *plain})
	if err != nil {
		return err
	}
	defer p.Close()
	at, err := serve(ctx, h, *listen)
	if err != nil {
		return err
	}
	fmt.Printf("stream %s\n", p.Addr())
	fmt.Printf("direct ws://%s/ws http://%s/rtc\n", at, at)
	if *relay != "" {
		go forward(ctx, p, *relay)
	}
	if *every > 0 {
		go func() {
			t := time.NewTicker(*every)
			defer t.Stop()
			for n := 1; ; n++ {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					_ = p.Put(ctx, textFrame(fmt.Sprint("tick ", n)))
				}
			}
		}()
	}
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				<-ctx.Done() // 标准输入关了也继续发布，直到收到信号
				return nil
			}
			if err := command(ctx, p, line); err != nil {
				fmt.Println("error", err)
			}
		}
	}
}

// forward 把流转发到中继，断了就隔一秒重连。
func forward(ctx context.Context, p *stream.Publication, url string) {
	for ctx.Err() == nil {
		c, err := streamws.Dial(ctx, url)
		if err == nil {
			fmt.Println("forwarding", url)
			err = p.Forward(ctx, c, stream.ForwardOptions{})
		}
		if ctx.Err() != nil {
			return
		}
		fmt.Println("forward ended:", err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func textFrame(s string) contract.Frame {
	return contract.Frame{Kind: contract.KindText, Codec: "text/plain", Data: []byte(s)}
}

func command(ctx context.Context, p *stream.Publication, line string) error {
	f := strings.Fields(line)
	if len(f) == 0 {
		return nil
	}
	switch f[0] {
	case "issue":
		fs := flag.NewFlagSet("issue", flag.ContinueOnError)
		ttl := fs.Duration("ttl", time.Hour, "有效期")
		rights := fs.String("rights", "subscribe", "subscribe、publish 或 subscribe,publish")
		kinds := fs.String("kinds", "", "只允许这些 Kind，逗号分隔；空表示不限")
		holder := fs.String("holder", "", "只允许这台机器用（voxstream id 打印的身份）")
		if err := fs.Parse(f[1:]); err != nil {
			return err
		}
		c := stream.Caveats{NotAfter: time.Now().Add(*ttl)}
		for _, r := range strings.Split(*rights, ",") {
			switch r {
			case "subscribe":
				c.Rights |= stream.RightSubscribe
			case "publish":
				c.Rights |= stream.RightPublish
			default:
				return fmt.Errorf("未知权限 %q", r)
			}
		}
		if *kinds != "" {
			for _, k := range strings.Split(*kinds, ",") {
				kk, ok := contract.ParseKind(k)
				if !ok {
					return fmt.Errorf("未知 Kind %q", k)
				}
				c.Kinds = append(c.Kinds, kk)
			}
		}
		if *holder != "" {
			pub, err := base64.RawURLEncoding.DecodeString(*holder)
			if err != nil || len(pub) != 32 {
				return errors.New("身份格式不对")
			}
			c.Holder = pub
		}
		t, err := p.Issue(c)
		if err != nil {
			return err
		}
		fmt.Println("token", t)
	case "revoke":
		if len(f) != 2 {
			return errors.New("revoke vt1.…")
		}
		t, err := stream.ParseToken(f[1])
		if err != nil {
			return err
		}
		p.RevokeToken(t)
		if p.Sealed() {
			if err := p.Rotate(ctx); err != nil {
				return err
			}
		}
		fmt.Println("revoked")
	case "rotate":
		if err := p.Rotate(ctx); err != nil {
			return err
		}
		fmt.Println("rotated")
	case "say":
		return p.Put(ctx, textFrame(strings.TrimSpace(strings.TrimPrefix(line, "say"))))
	case "key":
		k, ok := p.Key()
		if !ok {
			return errors.New("这个流不加密")
		}
		fmt.Println("key", k)
	case "members":
		fmt.Println("members", p.Members())
	default:
		return fmt.Errorf("未知命令 %q", f[0])
	}
	return nil
}

func cmdSubscribe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("subscribe", flag.ExitOnError)
	idPath := identityFlag(fs)
	url := fs.String("url", "", "ws://…/ws（WebSocket，直连或中继）或 http://…/rtc（WebRTC 点对点）")
	token := fs.String("token", "", "凭证")
	keyS := fs.String("key", "", "流密钥（vk1.…）；不给就用本机身份让所有者把密钥包过来")
	anon := fs.Bool("anon", false, "不出示本机身份")
	kinds := fs.String("kinds", "", "只要这些 Kind，逗号分隔")
	n := fs.Int("n", 0, "收到这么多帧就退出；0 一直收")
	fs.Parse(args)

	o := stream.SubscribeOptions{Token: *token}
	if !*anon {
		id, err := loadIdentity(*idPath)
		if err != nil {
			return err
		}
		o.Identity = id
	}
	if *keyS != "" {
		k, err := stream.ParseKey(*keyS)
		if err != nil {
			return err
		}
		o.Key = &k
	}
	if *kinds != "" {
		for _, k := range strings.Split(*kinds, ",") {
			kk, ok := contract.ParseKind(k)
			if !ok {
				return fmt.Errorf("未知 Kind %q", k)
			}
			o.Kinds = append(o.Kinds, kk)
		}
	}
	var c stream.Conn
	var err error
	switch {
	case strings.HasPrefix(*url, "ws://"), strings.HasPrefix(*url, "wss://"):
		c, err = streamws.Dial(ctx, *url)
	case strings.HasPrefix(*url, "http://"), strings.HasPrefix(*url, "https://"):
		c, err = streamrtc.Dial(ctx, *url, streamrtc.Config{})
	default:
		return errors.New("-url 要以 ws:// 或 http:// 开头")
	}
	if err != nil {
		return err
	}
	s, err := stream.Subscribe(ctx, c, o)
	if err != nil {
		return err
	}
	defer s.Close()
	fmt.Printf("subscribed rights=%s sealed=%v until=%s\n", s.Welcome.Rights, s.Welcome.Sealed, s.Welcome.NotAfter.Format(time.TimeOnly))
	got := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case f, ok := <-s.C():
			if !ok {
				return s.Err()
			}
			fmt.Printf("frame %s %s %q\n", f.Kind, f.Codec, f.Data)
			if got++; *n > 0 && got >= *n {
				return nil
			}
		}
	}
}
