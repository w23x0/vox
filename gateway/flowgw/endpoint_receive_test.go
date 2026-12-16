package flowgw_test

import (
	"context"
	"testing"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestEndpointRequestCandidates(t *testing.T) {
	want := routing.Info{Kind: routing.Text, Language: "en"}
	process := func(input, alias string, ms int) routing.LocalCandidates {
		return routing.LocalCandidates{
			Input: input, Info: routing.Info{Kind: routing.Voice}, Elapsed: endpointTiming(2, 4),
			Options: []routing.LocalOption{{ID: alias, Elapsed: endpointTiming(ms, ms+10)}},
		}
	}
	// 发布端处理固定为 100 ms，只改变同源副本的处理耗时。已有结果单独比较。
	for _, tc := range []struct {
		name     string
		receive  routing.LocalCandidates
		choice   string // 接收端获选的别名，走网络时为空
		withdraw bool
	}{
		{"receiver", process("copy", "local", 10), "local", false},
		{"publisher", process("copy", "local", 10000), "", false},
		{"existing", routing.LocalCandidates{Input: "result", Info: want, Elapsed: endpointTiming(500, 600)}, "result", false},
		{"withdraw", process("copy", "local", 10), "local", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetup(t)
			a, b := f.member(f.a), f.member(f.b)
			a.EstimateTransport()
			b.EstimateTransport()
			topic := f.topic(want)
			data := opts(f.a, f.publisher(topic, f.b))
			ups, err := a.Endpoints(data)
			f.must(err)
			downs, err := b.Endpoints(opts(f.b, f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)))
			f.must(err)
			dial := func(context.Context) (stream.Conn, error) { return f.dial(), nil }
			down, err := downs[0].RequestCandidates(f.ctx, dial, topic.Source, tc.receive)
			f.must(err)
			defer down.Close()
			up, err := ups[0].OfferCandidates(f.ctx, f.next(f.a, flowgw.Requested), process("original", "publish", 100), "")
			f.must(err)
			defer up.Close()

			local := tc.choice != ""
			upChannel, downChannel, upChoice := "up", "down", "publish"
			if local {
				upChannel, downChannel, upChoice = "", "", ""
			}
			check := func(x *flowgw.Exchange, e flowgw.Event, channel, choice string) {
				t.Helper()
				ch, id := x.Match(e)
				if x.AtReceiver(e) != local || ch != channel || id != choice {
					t.Fatalf("%s 选中 %v，通道 %q，别名 %q", e.Kind, e.Path, ch, id)
				}
				// 不能删掉获选的处理冒充现成结果。零步骤也要核对输入耗时。
				fake := e
				if len(e.Path.Steps) > 0 {
					fake.Path.Steps = nil
				} else {
					fake.Path.Input.Elapsed = routing.Timing{}
				}
				if x.AtReceiver(fake) {
					t.Fatal("篡改的事件仍被认作接收端本机路径", e.Kind)
				}
				f.rejectExchange(x, fake)
			}
			left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
			if len(tc.receive.Options) == 0 {
				if right.Path.Input.At != f.b.ID() || len(right.Path.Steps) != 0 {
					t.Fatal("已有结果应在接收端直接使用", right.Path)
				}
			} else {
				d, err := right.Proposal.Decision()
				f.must(err)
				if len(d.Paths) != 2 {
					t.Fatal("两端处理未在同一提案中比较", d.Paths)
				}
				for _, p := range d.Paths {
					if p.Excluded != "" || !p.Timing.First.Known() || len(p.Steps) == 0 {
						t.Fatalf("处理路径无法参与耗时比较 %+v", p)
					}
				}
			}
			check(up, left, upChannel, upChoice)
			check(down, right, downChannel, tc.choice)
			f.must(up.Accept(f.ctx, left))
			f.must(down.Accept(f.ctx, right))
			left, right = f.next(f.a, flowgw.Ready), f.next(f.b, flowgw.Ready)
			check(up, left, upChannel, upChoice)
			check(down, right, downChannel, tc.choice)
			if tc.withdraw {
				f.must(b.Cancel(f.ctx, down.ID()))
				if down.AtReceiver(right) {
					t.Fatal("撤回后仍允许本机执行")
				}
				f.rejectExchange(down, right)
				f.next(f.a, flowgw.Ended)
				f.rejectExchange(up, left)
				return
			}
			sender, err := up.Ready(left)
			f.must(err)
			receiver, err := down.Ready(right)
			f.must(err)
			if sender.AtReceiver != local || receiver.AtReceiver != local || sender.Choice != upChoice || receiver.Choice != tc.choice {
				t.Fatal("交付的处理位置或别名与提案不符", sender.Choice, receiver.Choice)
			}
			_, sendErr := up.Ready(left)
			_, receiveErr := down.Ready(right)
			if sendErr == nil || receiveErr == nil {
				t.Fatal("重复交付已经生效的选择", sendErr, receiveErr)
			}
			if !local {
				if sender.Data != data || receiver.Link == nil {
					t.Fatal("未交付获选的上行凭证和下行连接")
				}
				receiver.Link.Close()
				return
			}
			if sender.Link != nil || receiver.Link != nil || sender.Data != (node.DialOptions{}) || receiver.Data != (node.DialOptions{}) {
				t.Fatal("接收端本机完成时仍交付了连接或凭证")
			}
			f.must(a.Finish(f.ctx, up.ID()))
			f.must(b.Finish(f.ctx, down.ID()))
			for _, peer := range []*stream.Identity{f.a, f.b} {
				if end := f.next(peer, flowgw.Ended); end.ID != down.ID() || end.Reason != "finished" {
					t.Fatal(end)
				}
			}
		})
	}
}

func TestEndpointRequestCandidatesRequiresExactSource(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	eps, err := f.member(f.b).Endpoints(opts(f.b, f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)))
	f.must(err)
	dial := func(context.Context) (stream.Conn, error) { return f.dial(), nil }
	c := routing.LocalCandidates{Input: "result", Info: topic.Info}
	for _, change := range []func(*routing.Source){
		func(s *routing.Source) { s.Session = "other" },
		func(s *routing.Source) { s.Origin = f.c.ID() },
		func(s *routing.Source) { s.Track = "other" },
		func(s *routing.Source) { s.Speaker = "" },
		func(s *routing.Source) { s.Utterance = "43" },
	} {
		source := topic.Source
		change(&source)
		if x, err := eps[0].RequestCandidates(f.ctx, dial, source, c); err == nil {
			x.Close()
			t.Fatalf("接受了来源不符的结果 %+v", source)
		}
	}
}

// 相同的持续输出可以由发布端现有的流提供，也可以由这次批准的处理产生。
// 换一种声明不应把接收端独立批准的路径排除在比较之外。
func TestEndpointLiveOutputRanking(t *testing.T) {
	for _, tc := range []struct {
		name          string
		publishResult bool
		utterance     string
		localMS       int
		wantLocal     bool
	}{
		{"publisher processes", false, "", 10, true},
		{"publisher streams", true, "", 10, true},
		{"faster stream", true, "", 10000, false},
		{"same utterance", true, "42", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetup(t)
			a, b := f.member(f.a), f.member(f.b)
			a.EstimateTransport()
			b.EstimateTransport()
			topic := f.topic(routing.Info{Kind: routing.Text, Language: "en"})
			topic.Source.Utterance = tc.utterance
			pub, err := a.Endpoints(opts(f.a, f.publisher(topic, f.b)))
			f.must(err)
			sub, err := b.Endpoints(opts(f.b, f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)))
			f.must(err)
			processing := func(id string, ms int) routing.LocalCandidates {
				return routing.LocalCandidates{Input: "image", Info: routing.Info{Kind: routing.Image}, Elapsed: endpointTiming(3, 3),
					Options: []routing.LocalOption{{ID: id, Elapsed: endpointTiming(ms, ms)}}}
			}
			down, err := sub[0].RequestCandidates(f.ctx, func(context.Context) (stream.Conn, error) { return f.dial(), nil }, topic.Source, processing("local", tc.localMS))
			f.must(err)
			defer down.Close()
			c := processing("remote", 100)
			if tc.publishResult {
				c = routing.LocalCandidates{Input: "text", Info: topic.Info, Elapsed: c.Elapsed.Add(c.Options[0].Elapsed)}
			}
			up, err := pub[0].OfferCandidates(f.ctx, f.next(f.a, flowgw.Requested), c, "")
			f.must(err)
			defer up.Close()
			left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
			if up.AtReceiver(left) != tc.wantLocal || down.AtReceiver(right) != tc.wantLocal {
				t.Fatalf("获选路径 %v，理由 %s", right.Path, right.SelectionReason)
			}
			if tc.utterance == "" {
				d, err := right.Proposal.Decision()
				f.must(err)
				if len(d.Paths) != 2 {
					t.Fatalf("未同时比较两条路径 %+v", d)
				}
				if tc.publishResult {
					legacy := *right.Proposal
					legacy.Request.CompareLocal = false
					d, err := legacy.Decision()
					f.must(err)
					if d.Paths[d.Index].Input.At != f.a.ID() {
						t.Fatal("未开启比较时应优先交付现有结果")
					}
				}
			}
		})
	}
}

func TestEndpointLocalCandidateWithoutDownlink(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	receivers, err := f.member(f.b).Endpoints(opts(f.b, f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)))
	f.must(err)
	send, err := f.member(f.a).Endpoints(opts(f.a, f.publisher(topic, f.b)))
	f.must(err)
	fail := func(context.Context) (stream.Conn, error) { return nil, node.ErrOffline }
	if _, err := receivers[0].Request(f.ctx, fail); err == nil {
		t.Fatal("网络下行不可用时，普通订阅应失败")
	}
	c := routing.LocalCandidates{Input: "copy", Info: routing.Info{Kind: routing.Image}, Options: []routing.LocalOption{{ID: "read"}}}
	down, err := receivers[0].RequestCandidates(f.ctx, fail, topic.Source, c)
	f.must(err)
	defer down.Close()
	up, err := send[0].Offer(f.ctx, f.next(f.a, flowgw.Requested), routing.Timing{})
	f.must(err)
	defer up.Close()
	left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
	if !up.AtReceiver(left) || !down.AtReceiver(right) || len(right.Proposal.Request.Receive.Channels) > 0 {
		t.Fatal("下行不可达时没有保留独立授权的本机处理")
	}
	f.must(up.Accept(f.ctx, left))
	f.must(down.Accept(f.ctx, right))
	result, err := down.Ready(f.next(f.b, flowgw.Ready))
	f.must(err)
	if result.Choice != "read" || !result.AtReceiver || result.Link != nil {
		t.Fatal("没有交付本机选择")
	}
}
