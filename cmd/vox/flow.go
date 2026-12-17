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

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 命令行处理单条指定的输入或输出。一个发布端可同时服务多个获准的接收端。
// 桌面等需要并行收发的调用方在同一个 flowgw.Session 中处理多项需求。
type flowOptions struct {
	permit           flowgw.Permit
	data             node.DialOptions
	url, sessionFile string
	waitFor          int
}

func cmdFlow(args []string) error {
	fs := flag.NewFlagSet("vox flow", flag.ContinueOnError)
	ip := identityFlag(fs)
	var o flowOptions
	fs.StringVar(&o.url, "url", "", "服务地址 wss://…/v1/node")
	fs.StringVar(&o.sessionFile, "session-file", "", "这台机器的会话凭证文件")
	file := fs.String("token-file", "", "本次收发的 flow 凭证文件")
	fs.IntVar(&o.waitFor, "wait-for", 1, "发布前等待的接收者确认数")
	voice := fs.Bool("send-voice", false, "允许向获准的接收者发送声音")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || o.sessionFile == "" || *file == "" {
		return errors.New("用法：vox flow -url 地址 -session-file 文件 -token-file 文件")
	}
	if err := collaborationURL(o.url); err != nil {
		return err
	}
	token, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	o.data = node.DialOptions{Identity: id, Token: strings.TrimSpace(string(token))}
	o.permit, err = flowgw.Authorized(o.data)
	if err != nil {
		return err
	}
	p := o.permit
	if p.Process != nil {
		return errors.New("服务端代译请使用 vox translate -session-file 并确认模型和额度")
	}
	sender := p.Topic.Source.Origin == id.ID()
	if *voice != (sender && p.Topic.Info.Kind == routing.Voice) {
		return errors.New("仅声音发布方需要且必须设置 -send-voice")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return o.run(ctx, func(ctx context.Context, c stream.Conn) error {
		link, err := flowgw.Open(ctx, c, o.data)
		if err != nil {
			return err
		}
		defer link.Close()
		// 标准输入输出均为每行一个 contract.Frame，Data 由 JSON 编码为 base64。
		sent, done := make(chan error, 1), make(chan error, 1)
		go func() {
			sc := bufio.NewScanner(os.Stdin)
			sc.Buffer(nil, 2*stream.MaxMessage)
			for sc.Scan() {
				var f contract.Frame
				if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
					sent <- node.ErrBadRequest
					return
				}
				if err := link.Send(ctx, f); err != nil {
					sent <- err
					return
				}
			}
			if err := sc.Err(); err != nil {
				sent <- err
				return
			}
			sent <- link.End(ctx)
		}()
		go func() {
			_, err := link.Recv(ctx)
			if err == io.EOF {
				err = nil
			}
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case err := <-sent:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			return errors.New("等待信息流结束确认超时")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func (o flowOptions) run(ctx context.Context, publish func(context.Context, stream.Conn) error) error {
	raw, err := os.ReadFile(o.sessionFile)
	if err != nil {
		return err
	}
	ctrl := node.DialOptions{Identity: o.data.Identity, Token: strings.TrimSpace(string(raw))}
	session, err := stream.ParseToken(ctrl.Token)
	if err != nil {
		return err
	}
	t, err := stream.ParseToken(o.data.Token)
	if err != nil || !t.Addr().Equal(session.Addr()) {
		return stream.ErrWrongStream
	}
	p := o.permit
	sender := o.data.Identity.ID() == p.Topic.Source.Origin
	if o.waitFor < 1 || sender && o.waitFor > len(p.Audience) || !sender && o.waitFor != 1 {
		return errors.New("-wait-for 超出可用接收者范围")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	conn, err := streamws.Dial(ctx, o.url)
	if err != nil {
		return err
	}
	client, err := flowgw.Join(ctx, conn, ctrl)
	if err != nil {
		return err
	}
	defer client.Close()
	client.EstimateTransport()
	// 只使用 -token-file 明确选中的一张凭证，代译也沿用同一份授权。
	endpoints, err := client.Endpoints(o.data)
	if err != nil {
		return err
	}
	ep := endpoints[0]
	if !sender {
		return o.receive(ctx, client, ep)
	}
	fmt.Fprintln(os.Stderr, "已加入会话，等待接收需求")
	events := make(chan flowgw.Event)
	lost := make(chan error, 1)
	go func() {
		for {
			e, err := client.Recv(ctx)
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
	pending := make(map[string]*flowgw.Exchange)
	active := make(map[string]bool)
	var finished chan error
	for {
		select {
		case err := <-lost:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case err := <-finished:
			return err
		case e := <-events:
			var err error
			switch e.Kind {
			case flowgw.Requested:
				// flow 的帧和代译的 PCM 都来自标准输入，无法确认原始产生时刻。
				// 前段耗时留为未知，上行耗时仍由会话单独估算。
				pending[e.ID], err = ep.Offer(ctx, e, routing.Timing{})
			case flowgw.Proposed:
				err = pending[e.ID].Accept(ctx, e)
			case flowgw.Ready:
				var selection flowgw.Selection
				selection, err = pending[e.ID].Ready(e)
				delete(pending, e.ID)
				if err != nil {
					break
				}
				if selection.AtReceiver {
					// 该接收者在本机完成，不占用上行，也不计入等待发送的人数。
					err = client.Finish(ctx, e.ID)
					break
				}
				if selection.Data != o.data {
					return node.ErrDenied
				}
				active[e.ID] = true
				if finished == nil && len(active) >= o.waitFor {
					fmt.Fprintln(os.Stderr, "协商通过，开始发送")
					finished = make(chan error, 1)
					go func() {
						c, err := streamws.Dial(ctx, o.url)
						if err == nil {
							err = publish(ctx, c)
						}
						finished <- err
					}()
				}
			case flowgw.Ended:
				delete(pending, e.ID)
				delete(active, e.ID)
				if e.Reason != "finished" {
					fmt.Fprintln(os.Stderr, "需求结束", flowEndReason(e))
				}
			}
			// Recv 可能已读到对方撤回的 Ended。单项协商被拒不能中断其他接收者。
			if errors.Is(err, node.ErrDenied) {
				err = client.Cancel(ctx, e.ID)
			}
			if err != nil {
				return err
			}
		}
	}
}

// 仅展示本机核实的失败原因或已知协议码，防止远端任意文字进入终端。
func flowEndReason(e flowgw.Event) string {
	if e.Reason == "no_route" && e.SelectionReason != "" {
		return e.SelectionReason
	}
	switch e.Reason {
	case "no_route", "offline", "busy", "duplicate", "timeout", "denied", "unavailable", "cancelled", "too_large", "finished":
		return e.Reason
	default:
		return "原因未知"
	}
}

func (o flowOptions) receive(ctx context.Context, client *flowgw.Session, ep *flowgw.Endpoint) error {
	x, err := ep.Request(ctx, func(ctx context.Context) (stream.Conn, error) {
		return streamws.Dial(ctx, o.url)
	})
	if err != nil {
		return err
	}
	defer x.Close()
	var link *flowgw.Link
	for {
		e, err := client.Recv(ctx)
		if err != nil {
			return err
		}
		if e.Kind == flowgw.Requested {
			if err := client.Cancel(ctx, e.ID); err != nil {
				return err
			}
			continue
		}
		if e.ID != x.ID() {
			continue
		}
		if e.Kind == flowgw.Ended {
			return fmt.Errorf("协商结束（%s）", flowEndReason(e))
		}
		if e.Kind == flowgw.Proposed {
			if err := x.Accept(ctx, e); err != nil {
				return err
			}
		}
		if e.Kind == flowgw.Ready {
			selection, err := x.Ready(e)
			if err != nil {
				return err
			}
			link = selection.Link
			break
		}
	}
	defer link.Close()
	fmt.Fprintln(os.Stderr, "协商通过，开始接收")
	enc := json.NewEncoder(os.Stdout)
	for {
		f, err := link.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err = enc.Encode(f); err != nil {
			return err
		}
	}
}
