package flowgw_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func endpointTiming(firstMS, finalMS int) routing.Timing {
	return routing.Timing{
		First: routing.Delay{Duration: time.Duration(firstMS) * time.Millisecond, Basis: routing.Measured},
		Final: routing.Delay{Duration: time.Duration(finalMS) * time.Millisecond, Basis: routing.Measured},
	}
}

// 只提供协商所需的服务端耗时。
type endpointProcessor struct{}

func (endpointProcessor) Inspect(flowgw.Permit, stream.TokenID) (routing.Timing, bool, error) {
	return endpointTiming(30, 90), false, nil
}

func (endpointProcessor) ServeFlow(context.Context, *node.ServerConn, flowgw.Permit, func(context.Context, contract.Frame) error) (*contract.Usage, error) {
	return nil, node.ErrDenied
}

func (f *setup) requestEndpoint(topic flowgw.Topic) (*flowgw.Exchange, flowgw.Event) {
	f.t.Helper()
	token := f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)
	eps, err := f.member(f.b).Endpoints(opts(f.b, token))
	f.must(err)
	down, err := eps[0].Request(f.ctx, func(context.Context) (stream.Conn, error) { return f.dial(), nil })
	f.must(err)
	f.t.Cleanup(down.Close)
	return down, f.next(f.a, flowgw.Requested)
}

func (f *setup) rejectExchange(x *flowgw.Exchange, e flowgw.Event) {
	f.t.Helper()
	if id, choice := x.Match(e); id != "" || choice != "" {
		f.t.Fatalf("篡改的 %s 仍选中了 %s %s", e.Kind, id, choice)
	}
	var err error
	if e.Kind == flowgw.Proposed {
		err = x.Accept(f.ctx, e)
	} else {
		_, err = x.Ready(e)
	}
	if !errors.Is(err, node.ErrDenied) {
		f.t.Fatalf("未拒绝篡改的 %s，得到 %v", e.Kind, err)
	}
}

func TestEndpointCandidates(t *testing.T) {
	text := routing.Info{Kind: routing.Text, Language: "en"}
	for _, tc := range []struct {
		name, shared, want string
		count              int
	}{
		{"choose", "", "fast", 2},
		{"shared", "slow", "slow", 1},
		{"existing", "", "source", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetup(t)
			topic := f.topic(text)
			eps, err := f.member(f.a).Endpoints(opts(f.a, f.publisher(topic, f.b)))
			f.must(err)
			down, event := f.requestEndpoint(topic)
			c := routing.LocalCandidates{Input: "source", Info: text, Elapsed: endpointTiming(3, 6)}
			if tc.count > 0 {
				c.Info = routing.Info{Kind: routing.Image}
				c.Options = []routing.LocalOption{{ID: "slow", Elapsed: endpointTiming(42, 80)}, {ID: "fast", Elapsed: endpointTiming(8, 20)}}
			}
			up, err := eps[0].OfferCandidates(f.ctx, event, c, tc.shared)
			f.must(err)
			defer up.Close()
			left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
			if len(left.Proposal.Send.Models) != tc.count || left.Path.Input.Elapsed != c.Elapsed {
				t.Fatal("上行提交了多余的处理或丢失了输入耗时", left.Proposal.Send)
			}
			for _, m := range left.Proposal.Send.Models {
				if m.Payment != routing.Own || m.Input != c.Info || m.Output != text || !c.Allows(m.Name) {
					t.Fatal("处理范围与宿主批准的候选不符", m)
				}
			}
			if channel, id := up.Match(left); channel != "up" || id != tc.want {
				t.Fatal("发布方候选", channel, id)
			}
			if channel, id := down.Match(right); channel != "down" || id != "" {
				t.Fatal("接收方不应得到启动本机处理的选择", channel, id)
			}
			f.must(up.Accept(f.ctx, left))
			f.must(down.Accept(f.ctx, right))
			ready := f.next(f.a, flowgw.Ready)
			altered := ready
			altered.Path.Input.ID = "other"
			f.rejectExchange(up, altered)
			if ch, id := up.Match(ready); ch != "up" || id != tc.want {
				t.Fatal("确认后更换了候选", ch, id)
			}
			_, err = up.Ready(ready)
			f.must(err)
			sub, err := down.Ready(f.next(f.b, flowgw.Ready))
			f.must(err)
			sub.Link.Close()
		})
	}
}

func TestEndpointRejectsUnapprovedCandidates(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text, Language: "en"})
	eps, err := f.member(f.a).Endpoints(opts(f.a, f.publisher(topic, f.b)))
	f.must(err)
	_, event := f.requestEndpoint(topic)
	c := routing.LocalCandidates{Input: "image", Info: routing.Info{Kind: routing.Image}}
	reject := func(shared string, want error) {
		t.Helper()
		if _, err := eps[0].OfferCandidates(f.ctx, event, c, shared); !errors.Is(err, want) {
			t.Fatalf("候选 %+v，沿用 %q 得到 %v", c, shared, err)
		}
	}
	reject("", node.ErrDenied) // 只允许交付文字，不能原样发图。
	c.Options = []routing.LocalOption{{ID: "read"}}
	reject("image", node.ErrDenied)
	reject("other", node.ErrDenied)
	c.Options = append(c.Options, c.Options[0])
	reject("read", node.ErrBadRequest)
	c.Options[1].ID = c.Input
	reject("", node.ErrBadRequest)
}

func TestEndpointOfferLocalAcrossNodes(t *testing.T) {
	f := newSetup(t)
	f.broker.Processor = endpointProcessor{}
	f.member(f.a).EstimateTransport()
	f.member(f.b).EstimateTransport()
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
	zh := routing.Info{Kind: routing.Text, Language: "zh"}
	en := routing.Info{Kind: routing.Text, Language: "en"}
	grant := func(id string, pay routing.Payment) node.DialOptions {
		return opts(f.a, f.issue(flowgw.Permit{
			Topic: topic, Channel: id, Audience: []string{f.b.ID()},
			Process: &flowgw.Transform{Input: en, Model: "caption", Payment: pay},
		}, f.a))
	}
	chosen := grant("up", routing.Service)
	eps, err := f.member(f.a).Endpoints(grant("z", routing.Service), chosen, grant("other", routing.Delegated))
	f.must(err)
	down, requested := f.requestEndpoint(topic)
	in := routing.Input{ID: "mic", At: f.a.ID(), Source: topic.Source, Info: routing.Info{Kind: routing.Voice}, Elapsed: endpointTiming(3, 5)}
	asr := routing.Model{At: in.At, Name: "asr", Input: in.Info, Output: zh, Payment: routing.Own, Available: true, Authorized: true, Elapsed: endpointTiming(7, 15)}
	translate := routing.Model{At: in.At, Name: "translate", Input: zh, Output: en, Payment: routing.Own, Available: true, Authorized: true, Elapsed: endpointTiming(11, 25)}
	inputs, models := []routing.Input{in}, []routing.Model{asr, translate}
	up, err := eps[0].OfferLocal(f.ctx, requested, inputs, models)
	f.must(err)
	defer up.Close()
	inputs[0].ID = "changed"
	models[0].Payment = routing.Delegated

	left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
	if up.Channel(left) != "up" || down.Channel(right) != "down" || left.Path.Input != in || !slices.Equal(left.Path.Steps, right.Path.Steps) {
		t.Fatal("两端没有选中同一路径", left.Path, right.Path)
	}
	p := left.Proposal
	if len(p.Send.Channels) != 2 || p.Send.Channels[0].ID != "up" || p.Send.Channels[1].ID != "z" {
		t.Fatal("没有按凭证范围提交等价上行", p.Send.Channels)
	}
	steps := left.Path.Steps
	if len(steps) != 5 || steps[0] != asr || steps[1] != translate {
		t.Fatal(left.Path)
	}
	send, svc, recv := steps[2].(routing.Hop), steps[3].(routing.Model), steps[4].(routing.Hop)
	if send.Only != en || svc.Payment != routing.Service || svc.Via != send.ID || recv.Only != topic.Info ||
		send.Delay.Basis != routing.Estimated || recv.Delay.Basis != routing.Estimated {
		t.Fatal(steps)
	}
	decision, err := p.Decision()
	f.must(err)
	transport := send.Delay.Duration + recv.Delay.Duration
	want := routing.Timing{
		First: routing.Delay{Basis: routing.Estimated, Duration: transport + (3+7+11+30)*time.Millisecond},
		Final: routing.Delay{Basis: routing.Estimated, Duration: transport + (5+15+25+90)*time.Millisecond},
	}
	if got := decision.Paths[decision.Index].Timing; got != want {
		t.Fatalf("首条和定稿耗时得到 %+v，期望 %+v", got, want)
	}

	// 路径原样保留，单独换掉提案里的服务端付款方也不能投票。
	fake, proposal := left, *p
	proposal.Service.Models = maps.Clone(p.Service.Models)
	svc.Payment = routing.Delegated
	proposal.Service.Models[send.ID] = svc
	fake.Proposal = &proposal
	f.rejectExchange(up, fake)
	fake = left
	fake.Path.Steps = slices.Clone(steps)
	fake.Path.Steps[3] = svc
	f.rejectExchange(up, fake)
	send.ID = "z"
	fake.Path.Steps[2], fake.Path.Steps[3] = send, p.Service.Models["z"]
	f.rejectExchange(up, fake)

	f.must(up.Accept(f.ctx, left))
	f.must(down.Accept(f.ctx, right))
	ready := f.next(f.a, flowgw.Ready)
	fake = ready
	fake.Path.Steps = slices.Clone(ready.Path.Steps)
	fake.Path.Steps[3] = svc
	f.rejectExchange(up, fake)
	selected, err := up.Ready(ready)
	f.must(err)
	if selected.Data != chosen || selected.Permit.Input() != en || selected.Permit.Process.Payment != routing.Service {
		t.Fatal("交付的上行与获选路径不符")
	}
	rec, err := down.Ready(f.next(f.b, flowgw.Ready))
	f.must(err)
	defer rec.Link.Close()
}

func TestEndpointOfferLocalKeepsSelectedBranch(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	eps, err := f.member(f.a).Endpoints(opts(f.a, f.publisher(topic, f.b)))
	f.must(err)
	down, requested := f.requestEndpoint(topic)
	in := routing.Original(topic.Source, routing.Info{Kind: routing.Voice})
	other := in
	other.ID = "copy"
	model := func(name string, ms int) routing.Model {
		return routing.Model{At: in.At, Name: name, Input: in.Info, Output: topic.Info, Payment: routing.Own,
			Available: true, Authorized: true, Elapsed: endpointTiming(ms, ms)}
	}
	denied, offline, full := model("denied", 1), model("offline", 2), model("full", 3)
	denied.Authorized, offline.Available, full.AtLimit = false, false, true
	slow, fast := model("slow", 50), model("fast", 10)
	up, err := eps[0].OfferLocal(f.ctx, requested, []routing.Input{in, other}, []routing.Model{denied, offline, full, slow, fast})
	f.must(err)
	defer up.Close()
	left, right := f.next(f.a, flowgw.Proposed), f.next(f.b, flowgw.Proposed)
	if left.Path.Input != in || len(left.Path.Steps) != 3 || left.Path.Steps[0] != fast {
		t.Fatal("未选中较快的可用分支", left.Path)
	}

	// 即使同属本次声明、通道也未变，仍不能替换获选的输入或步骤。
	check := func(e flowgw.Event) {
		t.Helper()
		fake := e
		fake.Path.Input = other
		f.rejectExchange(up, fake)
		fake.Path.Input = in
		fake.Path.Input.Source.Utterance = "another"
		f.rejectExchange(up, fake)
		fake = e
		fake.Path.Steps = slices.Clone(e.Path.Steps)
		paid, foreign, changed := fast, fast, fast
		paid.Payment, foreign.At, changed.Elapsed = routing.Service, f.b.ID(), endpointTiming(1, 1)
		for _, m := range []routing.Model{slow, denied, offline, full, paid, foreign, changed, model("fake", 1)} {
			fake.Path.Steps[0] = m
			f.rejectExchange(up, fake)
		}
		h := e.Path.Steps[1].(routing.Hop)
		h.To = f.b.ID()
		fake.Path.Steps[0] = h // 不能跳过第一跳，去找后面的合法上行。
		f.rejectExchange(up, fake)
		fake.Path.Steps[0] = fast
		h = e.Path.Steps[1].(routing.Hop)
		h.Allowed = 0
		fake.Path.Steps[1] = h
		f.rejectExchange(up, fake)
	}
	check(left)
	fake := right
	fake.Path.Steps = slices.Clone(right.Path.Steps)
	last := fake.Path.Steps[2].(routing.Hop)
	last.From = f.a.ID()
	fake.Path.Steps[2] = last
	f.rejectExchange(down, fake)
	f.must(up.Accept(f.ctx, left))
	early := left
	early.Kind, early.Proposal = flowgw.Ready, nil
	f.rejectExchange(up, early)
	f.must(down.Accept(f.ctx, right))
	ready, receiving := f.next(f.a, flowgw.Ready), f.next(f.b, flowgw.Ready)
	check(ready)
	fake.Kind, fake.Proposal = flowgw.Ready, nil
	f.rejectExchange(down, fake)

	// 拒绝伪造事件不消耗真正的 Ready。控制连接读到 Ended 后仍能取出末帧。
	selected, err := up.Ready(ready)
	f.must(err)
	w, err := flowgw.Open(f.ctx, f.dial(), selected.Data)
	f.must(err)
	defer w.Close()
	f.must(w.Send(f.ctx, contract.Text("result")))
	f.must(w.End(f.ctx))
	f.next(f.b, flowgw.Ended)
	f.rejectExchange(down, right)
	rec, err := down.Ready(receiving)
	f.must(err)
	defer rec.Link.Close()
	f.check(rec.Link, contract.Text("result"))
	f.end(rec.Link)
	f.end(w)
}

func TestEndpointOfferLocalValidatesDeclarations(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	eps, err := f.member(f.a).Endpoints(opts(f.a, f.publisher(topic, f.b, f.c)))
	f.must(err)
	_, requested := f.requestEndpoint(topic)
	in := routing.Original(topic.Source, routing.Info{Kind: routing.Voice})
	m := routing.Model{At: in.At, Name: "asr", Input: in.Info, Output: topic.Info, Payment: routing.Own, Available: true, Authorized: true}
	fake := requested
	fake.Demand.Receiver = f.c.ID()
	if _, err := eps[0].OfferLocal(f.ctx, fake, []routing.Input{in}, []routing.Model{m}); !errors.Is(err, node.ErrDenied) {
		t.Fatal("同一凭证范围内更换接收者", err)
	}
	if _, err := eps[0].OfferLocal(f.ctx, requested, nil, []routing.Model{m}); !errors.Is(err, node.ErrBadRequest) {
		t.Fatal("未拒绝空输入", err)
	}
	for name, change := range map[string]func(*routing.Input, *routing.Model){
		"missing location": func(in *routing.Input, _ *routing.Model) { in.At = "" },
		"foreign input":    func(in *routing.Input, _ *routing.Model) { in.At = f.b.ID() },
		"missing source":   func(in *routing.Input, _ *routing.Model) { in.Source = routing.Source{} },
		"other utterance":  func(in *routing.Input, _ *routing.Model) { in.Source.Utterance = "43" },
		"foreign model":    func(_ *routing.Input, m *routing.Model) { m.At = f.srv.Identity.ID() },
		"service":          func(_ *routing.Input, m *routing.Model) { m.Payment = routing.Service },
		"delegated":        func(_ *routing.Input, m *routing.Model) { m.Payment = routing.Delegated },
	} {
		input, model := in, m
		change(&input, &model)
		if _, err := eps[0].OfferLocal(f.ctx, requested, []routing.Input{input}, []routing.Model{model}); !errors.Is(err, node.ErrBadRequest) {
			t.Fatalf("%s 未拒绝无效声明，得到 %v", name, err)
		}
	}
	m.Authorized = false
	up, err := eps[0].OfferLocal(f.ctx, requested, []routing.Input{in}, []routing.Model{m})
	f.must(err)
	defer up.Close()
	end := f.next(f.a, flowgw.Ended)
	if end.Reason != "no_route" || up.Channel(end) != "" {
		t.Fatal("缺少本机授权时不能发布原始输入", end)
	}
}
