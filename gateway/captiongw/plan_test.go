package captiongw_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 仅启用显式配置的操作。协商服务可以完全没有译文或语音入口。
func (f *fixture) planning(relay bool, ten *engine.Tenant, p captiongw.TranslationPolicy) {
	f.t.Helper()
	s := new(captiongw.Server)
	var translator *captiongw.Translator
	f.srv.Caption = nil
	if ten != nil {
		var err error
		translator, err = captiongw.NewTranslator(s, ten, p, nil)
		if err != nil {
			f.t.Fatal(err)
		}
		f.srv.Caption = s.Receive
		f.srv.Translate = translator.Serve
	}
	if relay {
		f.srv.Caption = s.Serve
	}
	planner := captiongw.NewPlanner(s, relay, translator, f.srv.Check)
	f.srv.Plan = planner.Serve
	f.srv.Session = planner.Sessions.ServeSession
}
func (f *fixture) planToken(id *stream.Identity) *stream.Token {
	f.t.Helper()
	p := captiongw.Pair{Session: f.route.Session, From: f.a.ID(), To: f.b.ID()}
	tok, err := p.Issue(f.srv.Identity, id.ID(), time.Now().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return tok
}

type plans struct {
	a, b   *captiongw.Agreement
	sender *stream.Token
}

func (p plans) close() { p.a.Close(); p.b.Close() }

type answer struct {
	plan *captiongw.Agreement
	err  error
}

func (f *fixture) negotiate(need captiongw.Need, supply captiongw.Supply, accept func(captiongw.Proposal) bool) (plans, error, error) {
	f.t.Helper()
	left, right := f.dial(), f.dial()
	sender, listener := f.planToken(f.a), f.planToken(f.b)
	result := make(chan answer, 1)
	go func() {
		b, err := captiongw.Negotiate(f.ctx, right, node.DialOptions{Identity: f.b, Token: listener.String()}, captiongw.Participant{Need: &need, Accept: accept})
		result <- answer{b, err}
	}()
	a, err := captiongw.Negotiate(f.ctx, left, node.DialOptions{Identity: f.a, Token: sender.String()}, captiongw.Participant{Offer: func(language string) (captiongw.Supply, error) {
		if language != need.Language {
			return captiongw.Supply{}, errors.New("wrong listener demand")
		}
		return supply, nil
	}})
	got := <-result
	return plans{a, got.plan, sender}, err, got.err
}

func (f *fixture) agree(need captiongw.Need, supply captiongw.Supply, want ...string) plans {
	f.t.Helper()
	p, aerr, berr := f.negotiate(need, supply, nil)
	if aerr != nil || berr != nil {
		f.t.Fatalf("agreement A %v B %v", aerr, berr)
	}
	f.t.Cleanup(p.close)
	if !reflect.DeepEqual(p.a.Proposal(), p.b.Proposal()) || !reflect.DeepEqual(p.a.Path(), p.b.Path()) || p.a.Choice() != p.b.Choice() || !slices.Equal(sequence(p.a.Path()), want) {
		d, _ := p.a.Proposal().Decision()
		f.t.Fatalf("got %q %q want %q, %+v", sequence(p.a.Path()), sequence(p.b.Path()), want, d)
	}
	return p
}

func (f *fixture) data(ctx context.Context) (stream.Conn, error) { return streamws.Dial(ctx, f.url) }
func pcm(source routing.Source) captiongw.Voice {
	frames := make(chan []byte, 1)
	frames <- []byte{1, 2, 3, 4}
	close(frames)
	return captiongw.Voice{Source: source, Format: contract.AudioFormat{Rate: 16000, Channels: 1, Codec: contract.CodecPCM16}, Frames: frames}
}

func (p plans) run(t *testing.T, a, b captiongw.Execution) []captiongw.Snapshot {
	t.Helper()
	var out []captiongw.Snapshot
	b.Display = func(ctx context.Context, s captiongw.Snapshot) error { out = append(out, s); return nil }
	done := make(chan error, 1)
	go func() { done <- p.b.Run(b) }()
	aerr := p.a.Run(a)
	if aerr != nil {
		p.a.Close()
	}
	berr := <-done
	if aerr != nil || berr != nil {
		t.Fatalf("run A %v B %v", aerr, berr)
	}
	if err := p.a.Run(a); !errors.Is(err, captiongw.ErrExecuted) {
		t.Fatalf("replayed audio: %v", err)
	}
	if err := p.b.Run(b); !errors.Is(err, captiongw.ErrExecuted) {
		t.Fatalf("replayed output: %v", err)
	}
	return out
}
func checkCaptions(t *testing.T, out []captiongw.Snapshot, want routing.Source) {
	t.Helper()
	if len(out) != 2 || out[0].Caption.ID == "" || out[0].Caption.ID != out[1].Caption.ID || out[0].Caption.Final || !out[1].Caption.Final || out[0].Language != "en" || out[0].Source != want || out[1].Source != want {
		t.Fatalf("output %+v", out)
	}
}

func known(ms int) routing.Delay {
	return routing.Delay{Duration: time.Duration(ms) * time.Millisecond, Basis: routing.Measured}
}
func local(ms int) captiongw.Local {
	return captiongw.Local{ID: "local", Available: true, Authorized: true, Elapsed: routing.Timing{First: known(ms), Final: known(ms + 40)}}
}

func sequence(path routing.Path) []string {
	steps := []string{path.Input.ID}
	for _, step := range path.Steps {
		switch s := step.(type) {
		case routing.Hop:
			steps = append(steps, s.ID)
		case routing.Model:
			steps = append(steps, s.Name)
		}
	}
	return steps
}
func (f *fixture) supply(track string) captiongw.Supply {
	source := routing.Source{Origin: f.a.ID(), Session: f.route.Session, Track: track}
	return captiongw.Supply{Offer: captiongw.Offer{Input: routing.Original(source, routing.Info{Kind: routing.Voice})}, Tokens: make(map[string]string)}
}
func (f *fixture) received(source routing.Source, delay int) routing.Input {
	return routing.Input{ID: "received", Source: source, At: f.b.ID(), Info: routing.Info{Kind: routing.Voice}, Elapsed: routing.Timing{First: known(delay), Final: known(delay)}}
}
func (f *fixture) need() captiongw.Need {
	return captiongw.Need{Language: "en", Channels: []captiongw.Channel{{ID: "down", Peer: f.srv.Identity.ID(), Kind: routing.Captions}}}
}
func (f *fixture) uplink(s *captiongw.Supply, id string, kind routing.Content, token string) {
	s.Offer.Channels = append(s.Offer.Channels, captiongw.Channel{ID: id, Peer: f.srv.Identity.ID(), Kind: kind})
	s.Tokens[id] = token
}
func (f *fixture) upload(source routing.Source, channel string) captiongw.Execution {
	return captiongw.Execution{Voices: map[string]captiongw.Voice{source.Track: pcm(source)}, Dial: map[string]captiongw.Dial{channel: f.data}}
}
func receiving(link *captiongw.Link) captiongw.Execution {
	return captiongw.Execution{Links: map[string]*captiongw.Link{"down": link}}
}
func modelAt(ten *engine.Tenant) map[string]captiongw.LocalModel {
	return map[string]captiongw.LocalModel{"local": {Tenant: ten, Profile: "live"}}
}

func TestGameWithoutAnyOtherVox(t *testing.T) {
	f := setup(t)
	ten, calls := dashTranslation(t, f)
	source := routing.Source{Origin: "received-audio", Session: "play", Track: "mix"}
	// 改显示位置时继续用同一模型和语句，听者也不需要发起任何节点连接。
	var first, second []captiongw.Snapshot
	display := &first
	err := captiongw.TranslateLocal(f.ctx, pcm(source), "en", captiongw.LocalModel{Tenant: ten, Profile: "live"}, func(_ context.Context, s captiongw.Snapshot) error {
		*display = append(*display, s)
		display = &second
		return nil
	})
	if err != nil || calls.Load() != 1 || len(first) != 1 || len(second) != 1 {
		t.Fatal(err, calls.Load(), first, second)
	}
	checkCaptions(t, append(first, second...), source)
}

func TestNegotiatedLocations(t *testing.T) {
	for _, where := range []string{"receiver", "origin", "service"} {
		t.Run(where, func(t *testing.T) {
			f := setup(t)
			ten, calls := dashTranslation(t, f)
			var service *engine.Tenant
			if where == "service" {
				service = ten
			}
			f.planning(where == "origin", service, servicePolicy())
			need := f.need()
			supply := f.supply("mic-1")
			supply.Offer.Input.Source.Speaker = "game-speaker"
			supply.Offer.Input.Source.Utterance = "game-17"
			source := supply.Offer.Input.Source
			var a, b captiongw.Execution
			var want []string
			if where != "receiver" {
				b = receiving(f.open(f.b, f.issue(f.route, f.b)))
			}
			switch where {
			case "receiver":
				need.Channels = nil
				need.Inputs = []routing.Input{f.received(source, 30)}
				need.Models = []captiongw.Local{local(50)}
				b.Models = modelAt(ten)
				b.Voices = map[string]captiongw.Voice{"received": pcm(source)}
				want = []string{"received", "local"}
			case "origin":
				supply.Offer.Models = []captiongw.Local{local(80)}
				f.uplink(&supply, "text", routing.Captions, f.issue(f.route, f.a).String())
				a = f.upload(source, "text")
				a.Models = modelAt(ten)
				want = []string{"mic-1", "local", "text", "down"}
			case "service":
				o, _ := f.translation(routing.Service)
				f.uplink(&supply, "audio", routing.Voice, o.Token)
				a = f.upload(source, "audio")
				want = []string{"mic-1", "audio", "live", "down"}
			}
			p := f.agree(need, supply, want...)
			got := p.run(t, a, b)
			checkCaptions(t, got, source)
			if !source.SameUtterance(got[1].Source) || source.Speaker != "game-speaker" || source.Utterance != "game-17" {
				t.Fatal("lost utterance identity")
			}
			if calls.Load() != 1 {
				t.Fatalf("model calls %d", calls.Load())
			}
			p.close()
			f.drained()
		})
	}
}

func TestPlanLimitedUserGrant(t *testing.T) {
	f := setup(t)
	target, owner, calls, grants := geminiVendor(t, f)
	policy := servicePolicy()
	policy.Service = nil
	policy.Delegated = map[string]contract.TranslationTarget{"live": target}
	f.planning(false, testTenant(t, nil), policy)
	receiver := f.open(f.b, f.issue(f.route, f.b))
	o, _ := f.translation(routing.Delegated)
	supply := f.supply("microphone")
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	need := f.need()
	p := f.agree(need, supply, supply.Offer.Input.ID, "audio", "live", "down")
	if grants.Load() != 0 || calls.Load() != 0 {
		t.Fatal("negotiation should not spend quota")
	}
	src := p.a.Proposal().Demand().Source
	a := f.upload(src, "audio")
	a.UserGrants = map[string]captiongw.LocalModel{"audio": {Tenant: owner, Profile: "mine"}}
	checkCaptions(t, p.run(t, a, receiving(receiver)), src)
	if grants.Load() != 1 || calls.Load() != 1 || p.a.Proposal().Service.Access["audio"].Payment != routing.Delegated {
		t.Fatal("incorrect user billing")
	}
}

func TestPlanOnlyDoesNotRelay(t *testing.T) {
	f := setup(t)
	f.planning(false, nil, servicePolicy())
	for _, op := range []string{node.OpCaption, node.OpTranslate, node.OpConnect, node.OpTalk} {
		if _, err := f.raw(f.a, f.planToken(f.a), node.Request{Op: op}); err == nil {
			t.Fatalf("plan credential accepted by %s", op)
		}
	}
	if _, err := f.raw(f.a, f.issue(f.route, f.a), node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrBadRequest) {
		t.Fatal(err)
	}
	msg, err := f.raw(f.a, f.planToken(f.a), node.Request{Op: node.OpPlan})
	if err != nil {
		t.Fatal(err)
	}
	c := msg.Talk()
	if err = c.SendFrame(f.ctx, contract.Text("hidden")); err != nil {
		t.Fatal(err)
	}
	end, err := c.Recv(f.ctx)
	if err != nil || !errors.Is(end.Err, node.ErrBadRequest) {
		t.Fatalf("frame accepted %v %v", end, err)
	}
	c.Close()
	f.drained()
	need := f.need()
	need.Inputs = []routing.Input{f.received(f.supply("mix").Offer.Input.Source, 1)}
	need.Models = []captiongw.Local{local(30)}
	supply := f.supply("different")
	supply.Offer.Models = []captiongw.Local{local(50)}
	f.uplink(&supply, "text", routing.Captions, f.issue(f.route, f.a).String())
	o, _ := f.translation(routing.Service)
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	_, aerr, berr := f.negotiate(need, supply, nil)
	if !errors.Is(aerr, routing.ErrNoRoute) || !errors.Is(berr, routing.ErrNoRoute) {
		t.Fatalf("combined unknown sources A %v B %v", aerr, berr)
	}
}

func TestBothMustAgreeAndEnforceChoice(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "ok")
	f.planning(true, ten, servicePolicy())
	recv := f.open(f.b, f.issue(f.route, f.b))
	send := f.issue(f.route, f.a)
	o, _ := f.translation(routing.Service)
	supply := f.supply("a")
	supply.Offer.Models = []captiongw.Local{local(40)}
	f.uplink(&supply, "text", routing.Captions, send.String())
	supply.Offer.Channels[0].Delay = known(30)
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	need := f.need()
	need.Inputs = []routing.Input{f.received(supply.Offer.Input.Source, 10)}
	need.Models = []captiongw.Local{local(10)}
	need.Channels[0].Delay = known(30)
	deny := func() {
		if _, err := f.raw(f.a, send, node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
			t.Fatalf("relay %v", err)
		}
		tok, _ := stream.ParseToken(o.Token)
		if _, err := f.raw(f.a, tok, node.Request{Op: node.OpTranslate}); !errors.Is(err, node.ErrDenied) {
			t.Fatalf("translation %v", err)
		}
	}
	deny()
	_, aerr, berr := f.negotiate(need, supply, func(captiongw.Proposal) bool { return false })
	if aerr == nil || !errors.Is(berr, node.ErrDenied) {
		t.Fatal(aerr, berr)
	}
	deny()
	p := f.agree(need, supply, "received", "local")
	deny()
	p.close()
	recv.Close()
	f.drained()
	// 游戏传输变慢，直连失败，按当前发送和接收权限选字幕中继。
	need.Inputs[0] = f.received(supply.Offer.Input.Source, 200)
	need.Channels = append(need.Channels, captiongw.Channel{ID: "peer", Peer: f.a.ID(), Kind: routing.Captions})
	recv = f.open(f.b, f.issue(f.route, f.b))
	p = f.agree(need, supply, "a", "local", "text", "down")
	other := f.issue(f.route, f.a)
	if _, err := f.raw(f.a, other, node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("replaced approved token %v", err)
	}
	source := p.a.Proposal().Demand().Source
	a := f.upload(source, "text")
	a.Models = modelAt(ten)
	checkCaptions(t, p.run(t, a, receiving(recv)), source)
	p.close()
	f.drained()
	// 授权撤销后只能继续用原本有权限的路线。
	f.rev.Revoke(send.IDs()[0], send.NotAfter())
	supply.Offer.Channels = supply.Offer.Channels[:1]
	recv = f.open(f.b, f.issue(f.route, f.b))
	p = f.agree(need, supply, "received", "local")
	if _, ok := p.b.Proposal().Service.Access["text"]; ok {
		t.Fatal("revoked grant advertised")
	}
	recv.Close()
	p.close()
}

func TestPlanStopsInFlightWhenControlLost(t *testing.T) {
	for _, drop := range []bool{true, false} {
		t.Run(fmt.Sprint("drop=", drop), func(t *testing.T) {
			f := setup(t)
			ten := fakeTenant(t, "hold")
			f.planning(false, ten, servicePolicy())
			receiver := f.open(f.b, f.issue(f.route, f.b))
			o, _ := f.translation(routing.Service)
			supply := f.supply("mic")
			f.uplink(&supply, "audio", routing.Voice, o.Token)
			need := f.need()
			p := f.agree(need, supply, supply.Offer.Input.ID, "audio", "live", "down")
			src := p.a.Proposal().Demand().Source
			done := make(chan error, 1)
			go func() { done <- p.a.Run(f.upload(src, "audio")) }()
			if c, err := receiver.Recv(f.ctx); err != nil || c.Final {
				t.Fatal(c, err)
			}
			if drop {
				p.b.Close()
			} else {
				f.rev.Revoke(p.sender.IDs()[0], p.sender.NotAfter())
				if n := f.srv.Recheck(); n != 1 {
					t.Fatal(n)
				}
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("recording kept running")
				}
			case <-f.ctx.Done():
				t.Fatal("no cancellation")
			}
			f.expectEnd(receiver, node.ErrOffline)
			receiver.Close()
			p.close()
			f.drained()
			if len(ten.Sessions()) != 0 {
				t.Fatal("model still running")
			}
		})
	}
}

func TestNegotiationUsesReceiptTimesOnlyAfterAuthorization(t *testing.T) {
	f := setup(t)
	f.planning(true, fakeTenant(t, "ok"), servicePolicy())
	o, _ := f.translation(routing.Service)
	supply := f.supply("a")
	supply.Offer.Models = []captiongw.Local{local(200)}
	f.uplink(&supply, "text", routing.Captions, f.issue(f.route, f.a).String())
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	need := f.need()
	need.Inputs = []routing.Input{f.received(supply.Offer.Input.Source, 50)}
	need.Models = []captiongw.Local{local(30)}
	link := f.open(f.b, f.issue(f.route, f.b))
	p := f.agree(need, supply, "received", "local")
	d, _ := p.a.Proposal().Decision()
	need.Observed = make(routing.Samples)
	for _, path := range d.Paths {
		switch strings.Join(sequence(path.Path), "/") {
		case "a/local/text/down":
			need.Observed[path.ID()] = routing.Timing{First: known(20), Final: known(110)}
		case "a/audio/live/down":
			need.Observed[path.ID()] = routing.Timing{First: known(20), Final: known(70)}
		}
	}
	p.close()
	link.Close()
	f.drained()
	for i, want := range [][]string{{"a", "audio", "live", "down"}, {"a", "local", "text", "down"}, {"received", "local"}} {
		link := f.open(f.b, f.issue(f.route, f.b))
		p := f.agree(need, supply, want...)
		d, _ := p.a.Proposal().Decision()
		if i < 2 && d.Paths[d.Index].Timing.First.Basis != routing.Measured {
			t.Fatal(d)
		}
		p.close()
		link.Close()
		f.drained()
		if len(supply.Offer.Channels) > 0 {
			supply.Offer.Channels = supply.Offer.Channels[:len(supply.Offer.Channels)-1]
		}
	}
}

func TestPlanDoesNotMisreportSpentQuotaAsMissingConsent(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "ok")
	f.planning(false, ten, servicePolicy())
	need := f.need()
	o, _ := f.translation(routing.Service)
	supply := f.supply("a")
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	b := f.open(f.b, f.issue(f.route, f.b))
	first := f.agree(need, supply, "a", "audio", "live", "down")
	src := first.a.Proposal().Demand().Source
	checkCaptions(t, first.run(t, f.upload(src, "audio"), receiving(b)), src)
	first.close()
	f.drained()
	// 第二次只有本机获准的模型还可用，即使上次代译的计时更快。
	need.Inputs = []routing.Input{f.received(src, 100)}
	need.Models = []captiongw.Local{local(500)}
	need.Observed = routing.Samples{first.a.Choice(): {First: known(20), Final: known(50)}}
	b = f.open(f.b, f.issue(f.route, f.b))
	second := f.agree(need, supply, "received", "local")
	so, ok := second.a.Proposal().Service.Access["audio"]
	if !ok || !so.AtLimit || !so.Elapsed.First.Known() || !so.Elapsed.Final.Known() {
		t.Fatal(so)
	}
	d, err := second.b.Proposal().Decision()
	if err != nil {
		t.Fatal(err)
	}
	var reason string
	for _, path := range d.Paths {
		if slices.Contains(sequence(path.Path), "audio") {
			reason = path.Excluded
		}
	}
	if !strings.Contains(reason, "上限") {
		t.Fatal(reason)
	}
	b.Close()
	second.close()
}

func TestReceiverRevokedAfterVoteBeforeAudio(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "ok")
	f.planning(false, ten, servicePolicy())
	recv := f.issue(f.route, f.b)
	link := f.open(f.b, recv)
	defer link.Close()
	o, _ := f.translation(routing.Service)
	supply := f.supply("mic")
	f.uplink(&supply, "audio", routing.Voice, o.Token)
	p := f.agree(f.need(), supply, "mic", "audio", "live", "down")
	f.rev.Revoke(recv.IDs()[0], recv.NotAfter())
	if n := f.srv.Recheck(); n != 1 {
		t.Fatal(n)
	}
	f.expectEnd(link, stream.ErrRevoked)
	for _, a := range []*captiongw.Agreement{p.a, p.b} {
		select {
		case <-a.Context().Done():
		case <-f.ctx.Done():
			t.Fatal("invalid route still active")
		}
	}
	err := p.a.Run(f.upload(p.a.Proposal().Demand().Source, "audio"))
	if err == nil || len(ten.Sessions()) != 0 {
		t.Fatal("started after revocation")
	}
}

func TestNoRouteKeepsVerifiedExclusions(t *testing.T) {
	f := setup(t)
	f.planning(true, nil, servicePolicy())
	supply := f.supply("mic")
	supply.Offer.Models = []captiongw.Local{local(5)}
	f.uplink(&supply, "text", routing.Captions, f.issue(f.route, f.a).String())
	var result routing.Decision
	_, aerr, berr := f.negotiate(f.need(), supply, func(p captiongw.Proposal) bool {
		result, _ = p.Decision()
		return true
	})
	if !errors.Is(aerr, routing.ErrNoRoute) || !errors.Is(berr, routing.ErrNoRoute) || result.Index != -1 || len(result.Paths) == 0 || result.Paths[0].Excluded == "" {
		t.Fatalf("missing verified no-route proposal %v %v %+v", aerr, berr, result)
	}
}

// 即使服务、会话和机器都相同，两种凭证也不能互相占用席位或代收请求。
func TestScopedAndMemberRequestsStayIsolated(t *testing.T) {
	f := setup(t)
	f.planning(false, nil, servicePolicy())
	m := flowgw.Membership{Session: f.route.Session, Peers: []string{f.a.ID()}}
	tok, err := m.Issue(f.srv.Identity, f.b.ID(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	s, err := flowgw.Join(f.ctx, f.dial(), node.DialOptions{Identity: f.b, Token: tok.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	supply := f.supply("mic")
	need := f.need()
	need.Inputs = []routing.Input{f.received(supply.Offer.Input.Source, 10)}
	need.Models = []captiongw.Local{local(5)}
	plan := f.agree(need, supply, "received", "local")
	defer plan.close()
	id, err := s.Request(f.ctx, flowgw.Request{Demand: plan.b.Proposal().Demand()})
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Recv(f.ctx)
	if err != nil || e.ID != id || e.Kind != flowgw.Ended || e.Reason != "offline" {
		t.Fatal(e, err)
	}
	finished := make(chan error, 1)
	go func() { finished <- plan.a.Finish() }()
	if err := plan.b.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
