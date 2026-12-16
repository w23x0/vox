package flowgw_test

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestExistingResultDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		deliver, subscribe, publish, local bool
	}{
		{name: "slower relay", deliver: true, subscribe: true, publish: true, local: true},
		{name: "no subscription", publish: true, local: true},
		{name: "no publish permission", subscribe: true, local: true},
		{name: "neither authorized", subscribe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetup(t)
			topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
			if tc.subscribe {
				f.reader(topic, f.b)
			}
			req := f.request(topic, f.b)
			offer := f.offer(topic, f.publisher(topic, f.b))
			if !tc.publish {
				offer.Tokens = nil
			}
			offer.Send.Inputs[0].Elapsed = endpointTiming(100, 200)
			voice := routing.Input{ID: "copy", At: f.b.ID(), Source: topic.Source, Info: routing.Info{Kind: routing.Voice}, Elapsed: endpointTiming(1, 1)}
			model := routing.Model{At: f.b.ID(), Name: "local", Input: voice.Info, Output: topic.Info, Payment: routing.Own,
				Available: true, Authorized: tc.local, Elapsed: endpointTiming(2, 5)}
			req.Receive.Inputs = []routing.Input{voice}
			req.Receive.Models = []routing.Model{model}
			local := routing.Path{Input: voice, Steps: []routing.Step{model}}
			req.Observed = routing.Samples{local.ID(): endpointTiming(2, 4)}

			if !tc.local && !tc.deliver {
				id, err := f.member(f.b).Request(f.ctx, req)
				f.must(err)
				f.next(f.a, flowgw.Requested)
				f.must(f.member(f.a).Offer(f.ctx, id, offer))
				for _, peer := range []*stream.Identity{f.a, f.b} {
					e := f.next(peer, flowgw.Ended)
					if e.ID != id || e.Reason != "no_route" || e.Proposal == nil {
						t.Fatal(e)
					}
					d, err := e.Proposal.Decision()
					if !errors.Is(err, routing.ErrNoRoute) || d.Index != -1 || len(d.Paths) != 2 || d.Paths[0].Excluded == "" || d.Paths[1].Excluded == "" {
						t.Fatalf("未保留交付和处理各自的拒绝原因，得到 %+v，错误 %v", d, err)
					}
				}
				return
			}

			e := f.agree(f.a, f.b, req, offer)
			if tc.deliver {
				if e.Path.Input != offer.Send.Inputs[0] || len(e.Path.Steps) != 2 {
					t.Fatal("应优先交付已有字幕", e.Path)
				}
				for _, step := range e.Path.Steps {
					if h, ok := step.(routing.Hop); !ok || h.Only != topic.Info {
						t.Fatal("已有字幕只需转发", step)
					}
				}
			} else if !reflect.DeepEqual(e.Path, local) {
				t.Fatal("只应处理接收方已有的同源副本", e.Path)
			}
		})
	}
}

func TestExistingResultFallbackKeepsUplinkScope(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
	server := f.srv.Identity.ID()
	ready := routing.Input{ID: "ready", At: f.a.ID(), Source: topic.Source, Info: topic.Info}
	voice := routing.Original(topic.Source, routing.Info{Kind: routing.Voice})
	text := routing.Info{Kind: routing.Text, Language: "zh"}
	local := routing.Model{At: f.a.ID(), Name: "asr", Input: voice.Info, Output: text, Payment: routing.Own, Available: true, Authorized: true}
	// 现成字幕不能经本机模型重写成文字、再交给服务转回同一份字幕。
	rewrite := local
	rewrite.Name, rewrite.Input = "rewrite", topic.Info
	remote := func(id string, input routing.Info, pay routing.Payment) routing.Model {
		return routing.Model{At: server, Name: "translate", Via: id, Input: input, Output: topic.Info, Payment: pay, Available: true, Authorized: true}
	}
	audio := remote("audio", voice.Info, routing.Service)
	written := remote("written", text, routing.Delegated)
	p := flowgw.Proposal{
		Request: f.request(topic, f.b),
		Send: flowgw.Resources{
			Inputs: []routing.Input{ready, voice}, Models: []routing.Model{local, rewrite},
			Channels: []flowgw.Channel{{ID: audio.Via, Peer: server, Info: voice.Info}, {ID: written.Via, Peer: server, Info: text}},
		},
		Service: flowgw.Service{
			ID: server, Subscriptions: []string{"down"},
			Outputs: map[string]routing.Info{audio.Via: topic.Info, written.Via: topic.Info},
			Models:  map[string]routing.Model{audio.Via: audio, written.Via: written},
		},
	}
	d, err := p.Decision()
	f.must(err)
	got := d.Paths[d.Index]
	if !strings.Contains(d.Reason, "无法直接交付") || got.Input != voice || len(got.Steps) != 4 || got.Steps[0] != local || got.Steps[2] != written ||
		got.Steps[1].(routing.Hop).Only != text || got.Steps[3].(routing.Hop).Only != topic.Info {
		t.Fatal("应在本机处理原声，只交付文字给获准的代译模型", got.Path)
	}
	p.Send.Channels = append(p.Send.Channels, flowgw.Channel{ID: "ready", Peer: server, Info: topic.Info})
	p.Service.Outputs["ready"] = topic.Info
	d, err = p.Decision()
	f.must(err)
	if d.Paths[d.Index].Input != ready || !strings.Contains(d.Reason, "优先交付已有结果") {
		t.Fatal(d)
	}
	p.Send.Channels = p.Send.Channels[:2]
	delete(p.Service.Outputs, "ready")
	p.Send.Models[0].Authorized = false
	if d, err := p.Decision(); !errors.Is(err, routing.ErrNoRoute) || d.Index != -1 {
		t.Fatal("缺少本机授权时不能改传原声", d, err)
	}

	// 未声明现成结果时，原本明确获准的语音上行仍可单独使用。
	p.Send.Inputs = []routing.Input{voice}
	d, err = p.Decision()
	f.must(err)
	if steps := d.Paths[d.Index].Steps; len(steps) != 3 || steps[1] != audio {
		t.Fatal(steps)
	}
}

func TestExistingResultFallbackCanDeliverSynthesizedVoice(t *testing.T) {
	f := newSetup(t)
	want := routing.Info{Kind: routing.Voice, Language: "en"}
	topic := f.topic(want)
	ready := routing.Input{ID: "ready", At: f.a.ID(), Source: topic.Source, Info: want}
	text := routing.Original(topic.Source, routing.Info{Kind: routing.Text, Language: "en"})
	server := f.srv.Identity.ID()
	synth := routing.Model{At: server, Via: "written", Name: "tts", Input: text.Info, Output: want, Payment: routing.Service, Available: true, Authorized: true}
	p := flowgw.Proposal{
		Request: f.request(topic, f.b),
		Send: flowgw.Resources{
			Inputs:   []routing.Input{ready, text},
			Channels: []flowgw.Channel{{ID: synth.Via, Peer: server, Info: text.Info}},
		},
		Service: flowgw.Service{
			ID: server, Subscriptions: []string{"down"},
			Outputs: map[string]routing.Info{synth.Via: want},
			Models:  map[string]routing.Model{synth.Via: synth},
		},
	}
	d, err := p.Decision()
	f.must(err)
	if got := d.Paths[d.Index]; got.Input != text || len(got.Steps) != 3 || got.Steps[1] != synth {
		t.Fatal(got.Path)
	}
}

func TestExistingResultSharesEnumerationLimit(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
	p := flowgw.Proposal{Request: f.request(topic, f.b), Service: flowgw.Service{ID: f.srv.Identity.ID()}}
	b := &p.Request.Receive
	voice := routing.Info{Kind: routing.Voice}
	// 52 份本机副本与 52 个模型的组合尚未超限，加上无法交付的成品就超限。
	// 按输入类型分批枚举会错误地得到可用的部分结果。
	for i := range 52 {
		id := strconv.Itoa(i)
		p.Send.Inputs = append(p.Send.Inputs, routing.Input{ID: id, At: f.a.ID(), Source: topic.Source, Info: topic.Info})
		b.Inputs = append(b.Inputs, routing.Input{ID: id, At: f.b.ID(), Source: topic.Source, Info: voice})
		b.Models = append(b.Models, routing.Model{At: f.b.ID(), Name: id, Input: voice, Output: topic.Info, Payment: routing.Own, Available: true, Authorized: true})
	}
	if d, err := p.Decision(); !errors.Is(err, routing.ErrTooComplex) || d.Index != -1 || len(d.Paths) != 0 {
		t.Fatalf("组合超限应整次失败，得到 %d 条路径，错误 %v", len(d.Paths), err)
	}
	p.Send.Inputs = nil
	_, err := p.Decision()
	f.must(err)
}

func TestExistingResultCaptionCompatibility(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
	voice := routing.Input{ID: "copy", At: f.b.ID(), Source: topic.Source, Info: routing.Info{Kind: routing.Voice}}
	p := captiongw.Proposal{
		Pair: captiongw.Pair{Session: topic.Source.Session, From: f.a.ID(), To: f.b.ID()},
		Need: captiongw.Need{Language: "en", Inputs: []routing.Input{voice},
			Models: []captiongw.Local{{ID: "local", Available: true, Authorized: true}}},
		Offer:   captiongw.Offer{Input: routing.Original(topic.Source, topic.Info)},
		Service: captiongw.Service{ID: f.srv.Identity.ID()},
	}
	d, err := p.Decision()
	f.must(err)
	path := d.Paths[d.Index].Path
	if path.Input != voice || len(path.Steps) != 1 || path.Steps[0].(routing.Model).Payment != routing.Own {
		t.Fatal("字幕端点未连通时应使用接收方自己的模型", path)
	}
}
