package captiongw_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 每次建一个独立的、由 B 认证的字幕入口。同一对参与方和语言可以有多条通道。
func (f *fixture) peerLinks() (*captiongw.Link, *captiongw.Link) {
	f.t.Helper()
	dst := &nodegw.Server{Identity: f.b, Caption: new(captiongw.Server).Serve}
	open := func(id *stream.Identity) *captiongw.Link {
		tok, err := f.route.Issue(f.b, id.ID(), time.Now().Add(time.Hour))
		if err != nil {
			f.t.Fatal(err)
		}
		c, s := stream.Pipe()
		go func() { _ = dst.Serve(f.ctx, s) }()
		link, err := captiongw.Open(f.ctx, c, node.DialOptions{Identity: id, Token: tok.String()})
		if err != nil {
			f.t.Fatal(err)
		}
		f.t.Cleanup(func() { link.Close() })
		return link
	}
	b := open(f.b)
	return open(f.a), b
}

func TestParallelCaptionChannelsChooseAndRun(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	f.planning(true, ten, servicePolicy())
	a1, b1 := f.peerLinks()
	a2, b2 := f.peerLinks()
	down := f.open(f.b, f.issue(f.route, f.b))
	defer down.Close()

	supply := f.supply("mic")
	supply.Offer.Models = []captiongw.Local{local(30)}
	need := f.need()
	need.Channels[0].Delay = known(20)
	source := supply.Offer.Input.Source
	need.Inputs = []routing.Input{f.received(source, 70)}
	need.Models = []captiongw.Local{local(45)}
	for i, id := range []string{"one", "two"} {
		supply.Offer.Channels = append(supply.Offer.Channels, captiongw.Channel{ID: id, Peer: f.b.ID(), Kind: routing.Captions, Delay: known([]int{120, 10}[i])})
		need.Channels = append(need.Channels, captiongw.Channel{ID: id, Peer: f.a.ID(), Kind: routing.Captions})
	}
	// 不相关端点上的值不应当发给协商服务。
	supply.Tokens["one"] = "never-send-this"
	send := f.issue(f.route, f.a)
	f.uplink(&supply, "text", routing.Captions, send.String())
	supply.Offer.Channels[2].Delay = known(80)
	o, _ := f.translation(routing.Service)
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	first := f.agree(need, supply, "mic", "local", "two")
	proposal := first.a.Proposal()
	d, err := proposal.Decision()
	if err != nil || len(d.Paths) != 5 {
		t.Fatal(d, err)
	}
	public, _ := json.Marshal(proposal)
	for _, secret := range supply.Tokens {
		if strings.Contains(string(public), secret) {
			t.Fatal("public proposal contains credential")
		}
	}
	// 对两个相同方向、相同信息类型的通道分别记录全程计时。
	need.Observed = make(routing.Samples)
	for _, path := range d.Paths {
		switch strings.Join(sequence(path.Path), "/") {
		case "mic/local/one":
			need.Observed[path.ID()] = routing.Timing{First: known(15), Final: known(80)}
		case "mic/local/two":
			need.Observed[path.ID()] = routing.Timing{First: known(90), Final: known(140)}
		}
	}
	if len(need.Observed) != 2 {
		t.Fatal("parallel timings collapsed")
	}
	first.close()
	// 允许下一次协商时改变声明顺序。两条字幕通道本身一直保持连接。
	down.Close()
	f.drained()
	down = f.open(f.b, f.issue(f.route, f.b))
	defer down.Close()
	slices.Reverse(need.Channels)
	p := f.agree(need, supply, "mic", "local", "one")
	if p.a.Choice() == first.a.Choice() {
		t.Fatal("same path ID")
	}
	// 只允许执行投票时达成一致的路线，事后修改外部切片、回调或查询结果均无效。
	changed := p.a.Proposal()
	changed.Offer.Channels[0].ID = "forged"
	clear(changed.Service.Access)
	clear(changed.Need.Observed)
	p.a.Path().Steps[0] = routing.Hop{}
	need.Channels[0].ID = "forged"
	supply.Offer.Channels[0].ID = "forged"
	if !slices.Equal(sequence(p.a.Path()), []string{"mic", "local", "one"}) || len(p.a.Proposal().Need.Observed) != 2 || len(p.a.Proposal().Service.Access) != 2 {
		t.Fatal("approved plan was mutated")
	}
	if _, err := f.raw(f.a, send, node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
		t.Fatal("unused service path became authorized", err)
	}
	a := captiongw.Execution{Voices: map[string]captiongw.Voice{"mic": pcm(source)}, Models: modelAt(ten), Links: map[string]*captiongw.Link{"one": a1, "two": a2}}
	b := captiongw.Execution{Links: map[string]*captiongw.Link{"one": b1, "two": b2, "down": down}}
	checkCaptions(t, p.run(t, a, b), source)
	if calls.Load() != 1 {
		t.Fatalf("calls %d", calls.Load())
	}
	// 未选中的端点仍能独立传输，无残留字幕，也没有被执行器关闭。
	marker := contract.Caption{ID: "later", Text: "ok", Role: contract.CaptionTarget, Final: true}
	if err := a2.Send(f.ctx, marker); err != nil {
		t.Fatal(err)
	}
	got, err := b2.Recv(f.ctx)
	if err != nil || got.ID != marker.ID {
		t.Fatal(err, got)
	}
	if err := a2.End(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, l := range []*captiongw.Link{b2, a2} {
		if _, err := l.Recv(f.ctx); err != io.EOF {
			t.Fatal(err)
		}
	}
}

func TestServerChannelsSeparateGrantsAndRevocation(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	f.planning(true, ten, servicePolicy())
	need, supply := f.need(), f.supply("ready")
	need.Channels[0].Delay = known(10)
	need.Inputs = []routing.Input{f.received(supply.Offer.Input.Source, 1)}
	need.Models = []captiongw.Local{local(1)}
	supply.Offer.Input.Info = routing.Info{Kind: routing.Captions, Language: "en"}
	supply.Offer.Input.Elapsed = routing.Timing{First: known(80), Final: known(100)}
	one, two := f.issue(f.route, f.a), f.issue(f.route, f.a)
	f.uplink(&supply, "one", routing.Captions, one.String())
	f.uplink(&supply, "two", routing.Captions, two.String())
	supply.Offer.Channels[0].Delay = known(90)
	supply.Offer.Channels[1].Delay = known(20)
	o, _ := f.translation(routing.Service)
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	b := f.open(f.b, f.issue(f.route, f.b))
	p := f.agree(need, supply, "ready", "two", "down")
	if _, ok := p.a.Proposal().Service.Access["audio"]; ok {
		t.Fatal("unneeded voice permission shared")
	}
	if _, err := f.raw(f.a, one, node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
		t.Fatal("wrong grant", err)
	}
	// 缺少选中通道的绑定时，另一条即使同样获准也不能静默替代。
	a := captiongw.Execution{Existing: map[string]<-chan captiongw.Snapshot{"ready": existing(supply.Offer.Input.Source)}, Dial: map[string]captiongw.Dial{"one": f.data}}
	if err := p.a.Run(a); !errors.Is(err, node.ErrNoRoute) {
		t.Fatal(err)
	}
	p.close()
	b.Close()
	f.drained()
	f.rev.Revoke(two.IDs()[0], two.NotAfter())
	need.Observed = routing.Samples{p.a.Choice(): {First: known(1), Final: known(2)}}
	b = f.open(f.b, f.issue(f.route, f.b))
	q := f.agree(need, supply, "ready", "one", "down")
	d, _ := q.b.Proposal().Decision()
	found := false
	for _, path := range d.Paths {
		if path.ID() == p.a.Choice() {
			found = strings.Contains(path.Excluded, "授权")
		}
	}
	if !found {
		t.Fatal("revoked route still eligible", d)
	}
	out := q.run(t, a, receiving(b))
	checkCaptions(t, out, supply.Offer.Input.Source)
	if calls.Load() != 0 || out[0].Caption.ID != "prior" {
		t.Fatal("retranslated existing captions")
	}
}

func TestEachAudioChannelOnlyOffersItsOwnModel(t *testing.T) {
	f := setup(t)
	model := engine.Profile{Driver: "captiongw-test", Config: json.RawMessage(`"ok"`)}
	ten := testTenant(t, map[string]engine.Profile{"live": model, "second": model})
	policy := servicePolicy()
	policy.Service = append(policy.Service, "second")
	f.planning(false, ten, policy)
	b := f.open(f.b, f.issue(f.route, f.b))
	need, supply := f.need(), f.supply("mic")
	var other *stream.Token
	for i, name := range policy.Service {
		tr := captiongw.Translation{Route: f.route, Profile: name, Payment: routing.Service}
		tok, err := tr.Issue(f.srv.Identity, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			other = tok
		}
		f.uplink(&supply, "for-"+name, routing.Voice, tok.String())
	}
	p := f.agree(need, supply, "mic", "for-live", "live", "down")
	d, err := p.a.Proposal().Decision()
	if err != nil || len(d.Paths) != 2 {
		t.Fatal("mixed model authorizations", err, d)
	}
	for _, path := range d.Paths {
		h := path.Steps[0].(routing.Hop)
		m := path.Steps[1].(routing.Model)
		if h.ID != "for-"+m.Name || m.Via != h.ID {
			t.Fatal(path)
		}
	}
	if _, err := f.raw(f.a, other, node.Request{Op: node.OpTranslate}); !errors.Is(err, node.ErrDenied) {
		t.Fatal("accepted wrong model", err)
	}
	checkCaptions(t, p.run(t, f.upload(supply.Offer.Input.Source, "for-live"), receiving(b)), supply.Offer.Input.Source)
}

func TestReceiverHasResultAlready(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	f.planning(true, ten, servicePolicy())
	need, supply := f.need(), f.supply("mic")
	src := supply.Offer.Input.Source
	received := f.received(src, 55)
	received.Info = routing.Info{Kind: routing.Captions, Language: "en"}
	need.Inputs = []routing.Input{f.received(src, 1), received}
	need.Inputs[0].ID = "sound"
	need.Models = []captiongw.Local{local(1)}
	o, _ := f.translation(routing.Service)
	f.uplink(&supply, "voice", routing.Voice, o.Token)
	p := f.agree(need, supply, "received")
	b := captiongw.Execution{Models: modelAt(ten), Existing: map[string]<-chan captiongw.Snapshot{"received": existing(src)}}
	out := p.run(t, captiongw.Execution{}, b)
	checkCaptions(t, out, src)
	if calls.Load() != 0 || out[0].Caption.ID != "prior" {
		t.Fatal("already fulfilled demand spent quota")
	}
}

func TestChannelAndSourceValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*captiongw.Proposal)
	}{
		{"duplicate endpoint", func(p *captiongw.Proposal) { p.Offer.Channels = append(p.Offer.Channels, p.Offer.Channels[0]) }},
		{"duplicate local model", func(p *captiongw.Proposal) { p.Offer.Models = append(p.Offer.Models, local(1)) }},
		{"forged peer", func(p *captiongw.Proposal) { p.Offer.Channels[0].Peer = "other" }},
		{"unrelated access", func(p *captiongw.Proposal) { p.Service.Access = map[string]captiongw.Access{"forged": {}} }},
		{"changed content", func(p *captiongw.Proposal) { p.Offer.Channels[0].Kind = routing.Voice }},
		{"mixed permissions", func(p *captiongw.Proposal) { p.Offer.Channels[0].Kind = routing.Captions | routing.Voice }},
		{"forged timing key", func(p *captiongw.Proposal) { p.Need.Observed = routing.Samples{"direct": {First: known(1)}} }},
		{"forged origin", func(p *captiongw.Proposal) { p.Offer.Input.Source.Origin = p.Pair.To }},
		{"forged input location", func(p *captiongw.Proposal) { p.Offer.Input.At = p.Pair.To }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			p := captiongw.Proposal{Pair: captiongw.Pair{Session: f.route.Session, From: f.a.ID(), To: f.b.ID()}, Need: f.need(), Offer: f.supply("mic").Offer, Service: captiongw.Service{ID: f.srv.Identity.ID()}}
			p.Offer.Channels = []captiongw.Channel{{ID: "one", Peer: f.b.ID(), Kind: routing.Captions}}
			p.Offer.Models = []captiongw.Local{local(10)}
			p.Need.Channels = []captiongw.Channel{{ID: "one", Peer: f.a.ID(), Kind: routing.Captions}}
			if _, err := p.Decision(); err != nil {
				t.Fatal(err)
			}
			tc.edit(&p)
			if _, err := p.Decision(); !errors.Is(err, node.ErrBadRequest) {
				t.Fatal(err)
			}
		})
	}
}

func TestNoMatchingPeerOrBinding(t *testing.T) {
	f := setup(t)
	f.planning(false, nil, servicePolicy())
	supply := f.supply("mic")
	supply.Offer.Channels = []captiongw.Channel{{ID: "one", Peer: f.b.ID(), Kind: routing.Captions}}
	supply.Offer.Models = []captiongw.Local{local(1)}
	need := captiongw.Need{Language: "en", Channels: []captiongw.Channel{{ID: "two", Peer: f.a.ID(), Kind: routing.Captions}}}
	_, aerr, berr := f.negotiate(need, supply, nil)
	if !errors.Is(aerr, routing.ErrNoRoute) || !errors.Is(berr, routing.ErrNoRoute) {
		t.Fatal(aerr, berr)
	}
	f.drained()
	need.Channels[0].ID = "one"
	plan := f.agree(need, supply, "mic", "local", "one")
	ten, calls := dashTranslation(t, f)
	wrong, _ := f.peerLinks()
	a := captiongw.Execution{Links: map[string]*captiongw.Link{"two": wrong}, Models: modelAt(ten), Voices: map[string]captiongw.Voice{"mic": pcm(supply.Offer.Input.Source)}}
	if err := plan.a.Run(a); !errors.Is(err, stream.ErrForbidden) || calls.Load() != 0 {
		t.Fatal(err, calls.Load())
	}
	select {
	case <-plan.b.Context().Done():
	case <-f.ctx.Done():
		t.Fatal(context.Cause(f.ctx))
	}
}

func TestChooseReceivedInputAndLocalModelIndependently(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	f.planning(false, nil, servicePolicy())
	supply := f.supply("mic")
	src := supply.Offer.Input.Source
	slower, sooner := f.received(src, 90), f.received(src, 10)
	slower.ID, sooner.ID = "copy-1", "copy-2"
	one, two := local(70), local(20)
	one.ID, two.ID = "one", "two"
	need := captiongw.Need{Language: "en", Inputs: []routing.Input{slower, sooner}, Models: []captiongw.Local{one, two}}
	accept := func(p captiongw.Proposal) bool {
		d, err := p.Decision()
		if err != nil || len(d.Paths) != 4 || !slices.Equal(sequence(d.Paths[d.Index].Path), []string{"copy-2", "two"}) {
			return false
		}
		// 回调拿到的是副本。
		p.Need.Inputs[1].ID = "other"
		p.Need.Models[1].ID = "other"
		return true
	}
	p, aerr, berr := f.negotiate(need, supply, accept)
	if aerr != nil || berr != nil {
		t.Fatal(aerr, berr)
	}
	defer p.close()
	if p.b.Proposal().Need.Inputs[1].ID != "copy-2" || p.b.Proposal().Need.Models[1].ID != "two" {
		t.Fatal("mutated proposal")
	}
	b := captiongw.Execution{Voices: map[string]captiongw.Voice{"copy-2": pcm(src)}, Models: map[string]captiongw.LocalModel{"two": {Tenant: ten, Profile: "live"}}}
	checkCaptions(t, p.run(t, captiongw.Execution{}, b), src)
	if calls.Load() != 1 {
		t.Fatalf("model calls %d", calls.Load())
	}
}
