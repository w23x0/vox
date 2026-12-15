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
	"time"

	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// vox captions 只传已生成的译文。凭证限定方向，收端向 stdout 写 JSON 行，发端从 stdin 逐行读。
func cmdCaptions(args []string) (result error) {
	fs := flag.NewFlagSet("vox captions", flag.ContinueOnError)
	ip := identityFlag(fs)
	plan := planOptions(fs)
	url := fs.String("url", "", "字幕中继地址 ws(s)://…/v1/node")
	path := fs.String("token-file", "", "服务端给本机签发的 caption 凭证文件")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *url == "" || *path == "" {
		return errors.New("用法：vox captions -url ws(s)://…/v1/node -token-file 文件")
	}
	if err := collaborationURL(*url); err != nil {
		return err
	}
	b, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := node.DialOptions{Identity: id, Token: strings.TrimSpace(string(b))}
	r, err := captiongw.AuthorizedRoute(o)
	if err != nil {
		return err
	}
	if plan.file == "" && plan.track != "" {
		return errors.New("-track 仅与 -plan-file 同时使用")
	}
	if plan.file != "" && r.From == id.ID() {
		agreement, err := plan.start(ctx, *url, o, r, routing.Captions)
		if err != nil {
			return err
		}
		defer finishPlan(agreement, &result)
		ctx = agreement.Context()
	}
	conn, err := streamws.Dial(ctx, *url)
	if err != nil {
		return err
	}
	link, err := captiongw.Open(ctx, conn, o)
	if err != nil {
		return err
	}
	defer link.Close()
	if !link.Sender() {
		fmt.Fprintln(os.Stderr, "已订阅译文字幕")
		if plan.file != "" {
			agreement, err := plan.start(ctx, *url, o, r, routing.Captions)
			if err != nil {
				return err
			}
			defer finishPlan(agreement, &result)
			ctx = agreement.Context()
		}
		enc := json.NewEncoder(os.Stdout)
		for {
			c, err := link.Recv(ctx)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := enc.Encode(c); err != nil {
				return err
			}
		}
	}

	fmt.Fprintln(os.Stderr, "已连接字幕接收方")
	// 即使 stdin 一直没有新行，撤权、退出或对端掉线也要及时结束进程。
	sent := make(chan error, 1)
	go func() { sent <- publish(ctx, link, os.Stdin) }()
	finished := make(chan error, 1)
	go func() {
		_, err := link.Recv(ctx)
		if err == io.EOF {
			err = nil
		}
		finished <- err
	}()
	select {
	case err := <-finished:
		return err
	case err := <-sent:
		if err != nil {
			return err
		}
	}
	select {
	case err := <-finished:
		return err
	case <-time.After(10 * time.Second):
		return errors.New("等待字幕中继确认结束超时")
	}
}

func publish(ctx context.Context, link *captiongw.Link, in io.Reader) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, stream.MaxMessage)
	for line := 1; sc.Scan(); line++ {
		c, err := captiongw.Decode(sc.Bytes())
		if err != nil {
			return fmt.Errorf("第 %d 行：%w", line, err)
		}
		if err := link.Send(ctx, c); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return link.End(ctx)
}
