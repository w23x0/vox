package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

type planFlags struct{ file, track string }

func planOptions(fs *flag.FlagSet) *planFlags {
	p := new(planFlags)
	fs.StringVar(&p.file, "plan-file", "", "协商凭证文件。服务端启用 -plan 时两方都要提供")
	fs.StringVar(&p.track, "track", "", "发送端本次原声流的标识，使用 -plan-file 发送时必填")
	return p
}

// 两个命令只声明各自实际能走的通道。要一起比较游戏语音、直连等路线用 Go 接口。
func (p *planFlags) start(ctx context.Context, url string, data node.DialOptions, r captiongw.Route, content routing.Content) (*captiongw.Agreement, error) {
	raw, err := os.ReadFile(p.file)
	if err != nil {
		return nil, err
	}
	o := node.DialOptions{Identity: data.Identity, Token: strings.TrimSpace(string(raw))}
	plan, err := stream.ParseToken(o.Token)
	if err != nil {
		return nil, err
	}
	proof, err := stream.ParseToken(data.Token)
	if err != nil || !plan.Addr().Equal(proof.Addr()) {
		return nil, stream.ErrWrongStream
	}
	server := stream.EncodeID(plan.Addr().Owner)
	who := captiongw.Participant{EstimateTransport: true}
	if data.Identity.ID() == r.To {
		if p.track != "" {
			return nil, errors.New("接收端只需选择译文语言，不能指定发声者的 -track")
		}
		who.Need = &captiongw.Need{Language: r.Language, Channels: []captiongw.Channel{{ID: "downlink", Peer: server, Kind: routing.Captions}}}
	} else {
		if p.track == "" {
			return nil, errors.New("协商发送时需要 -track 标识本次原声流")
		}
		who.Offer = func(lang string) (captiongw.Supply, error) {
			if lang != r.Language {
				return captiongw.Supply{}, errors.New("接收方需要的语种与凭证不符")
			}
			source := routing.Source{Session: r.Session, Origin: r.From, Track: p.track}
			// -track 只能标识来源，无法确定标准输入的原声或字幕此前耗时。
			input := routing.Input{ID: source.Track, At: source.Origin, Source: source, Info: routing.Info{Kind: content}}
			if content == routing.Captions {
				input.Info.Language = lang
			}
			supply := captiongw.Supply{
				Offer:  captiongw.Offer{Input: input, Channels: []captiongw.Channel{{ID: "uplink", Peer: server, Kind: content}}},
				Tokens: map[string]string{"uplink": data.Token},
			}
			return supply, nil
		}
	}
	who.Accept = func(proposal captiongw.Proposal) bool {
		if proposal.Route() != r {
			return false
		}
		d, err := proposal.Decision()
		if err != nil {
			for _, assessment := range d.Paths {
				fmt.Fprintln(os.Stderr, assessment.Path, assessment.Excluded)
			}
			return false
		}
		for _, step := range d.Paths[d.Index].Steps {
			if h, ok := step.(routing.Hop); ok && h.Supports == content {
				if data.Identity.ID() == r.From && h.From == r.From && h.To == server {
					return true
				}
				if data.Identity.ID() == r.To && h.From == server && h.To == r.To {
					return true
				}
			}
		}
		return false
	}
	conn, err := streamws.Dial(ctx, url)
	if err != nil {
		return nil, err
	}
	a, err := captiongw.Negotiate(ctx, conn, o, who)
	if err != nil {
		return nil, err
	}
	d, _ := a.Proposal().Decision()
	fmt.Fprintln(os.Stderr, "协商通过", d.Reason)
	return a, nil
}

func finishPlan(plan *captiongw.Agreement, result *error) {
	if plan == nil {
		return
	}
	defer plan.Close()
	if *result == nil {
		*result = plan.Finish()
	}
}
