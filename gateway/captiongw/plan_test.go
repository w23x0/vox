package captiongw_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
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

func (f *fixture) agree(need captiongw.Need, supply captiongw.Supply, want string) plans {
	f.t.Helper()
	p, aerr, berr := f.negotiate(need, supply, nil)
	if aerr != nil || berr != nil {
		f.t.Fatalf("agreement A %v B %v", aerr, berr)
	}
	f.t.Cleanup(p.close)
	if p.a.Proposal() != p.b.Proposal() || p.a.Choice() != want || p.b.Choice() != want {
		d, _ := p.a.Proposal().Decision()
		f.t.Fatalf("got %q %q want %q, %+v", p.a.Choice(), p.b.Choice(), want, d)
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
func local(ms int) routing.Local {
	return routing.Local{Available: true, Authorized: true, Elapsed: routing.Timing{First: known(ms), Final: known(ms + 40)}}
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
	for _, where := range []string{routing.Game, routing.Relay, routing.Translate} {
		t.Run(where, func(t *testing.T) {
			f := setup(t)
			ten, calls := dashTranslation(t, f)
			var service *engine.Tenant
			if where == routing.Translate {
				service = ten
			}
			f.planning(where == routing.Relay, service, servicePolicy())
			need := captiongw.Need{Language: "en"}
			supply := captiongw.Supply{Track: "mic-1", Speaker: routing.Speaker{ID: "game-speaker", Utterance: "game-17"}}
			var a, b captiongw.Execution
			if where != routing.Game {
				b.Receive = f.open(f.b, f.issue(f.route, f.b))
				need.Listener.Receive = true
				a.Dial = f.data
			}
			switch where {
			case routing.Game:
				need.Listener.GameTrack = supply.Track
				need.Listener.GameSpeaker = supply.Speaker.ID
				need.Listener.GameUtterance = supply.Speaker.Utterance
				need.Listener.Model = local(50)
				b.Model = captiongw.LocalModel{Tenant: ten, Profile: "live"}
			case routing.Relay:
				supply.Speaker.Model = local(80)
				supply.Speaker.SendCaptions = true
				supply.RelayToken = f.issue(f.route, f.a).String()
				a.Model = captiongw.LocalModel{Tenant: ten, Profile: "live"}
			case routing.Translate:
				o, _ := f.translation(routing.Service)
				supply.TranslationToken = o.Token
				supply.Speaker.SendVoice = true
			}
			p := f.agree(need, supply, where)
			source := p.a.Proposal().Demand().Source
			// 未选中的一端没有模型和音频输入。
			if where == routing.Game {
				b.Voice = pcm(source)
			} else {
				a.Voice = pcm(source)
			}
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
	supply := captiongw.Supply{Track: "microphone", Speaker: routing.Speaker{SendVoice: true}, TranslationToken: o.Token}
	need := captiongw.Need{Language: "en", Listener: routing.Listener{Receive: true}}
	p := f.agree(need, supply, routing.Translate)
	if grants.Load() != 0 || calls.Load() != 0 {
		t.Fatal("negotiation should not spend quota")
	}
	src := p.a.Proposal().Demand().Source
	a := captiongw.Execution{Voice: pcm(src), Dial: f.data, UserGrant: captiongw.LocalModel{Tenant: owner, Profile: "mine"}}
	checkCaptions(t, p.run(t, a, captiongw.Execution{Receive: receiver}), src)
	if grants.Load() != 1 || calls.Load() != 1 || p.a.Proposal().Service.Payment != routing.Delegated {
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
	need := captiongw.Need{Language: "en", Listener: routing.Listener{GameTrack: "mix", Model: local(30), Receive: true}}
	supply := captiongw.Supply{Track: "different", Speaker: routing.Speaker{Model: local(50), SendCaptions: true, SendVoice: true}}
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
	need := captiongw.Need{Language: "en", Listener: routing.Listener{GameTrack: "a", Model: local(10), GameDelay: known(10), Receive: true, Downlink: known(30)}}
	supply := captiongw.Supply{Track: "a", Speaker: routing.Speaker{Model: local(40), SendCaptions: true, TextUplink: known(30), SendVoice: true}, RelayToken: send.String(), TranslationToken: o.Token}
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
	p := f.agree(need, supply, routing.Game)
	deny()
	p.close()
	recv.Close()
	f.drained()
	// 游戏传输变慢，直连失败，按当前发送和接收权限选字幕中继。
	need.Listener.GameDelay = known(200)
	need.Listener.Direct = true
	recv = f.open(f.b, f.issue(f.route, f.b))
	p = f.agree(need, supply, routing.Relay)
	other := f.issue(f.route, f.a)
	if _, err := f.raw(f.a, other, node.Request{Op: node.OpCaption}); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("replaced approved token %v", err)
	}
	source := p.a.Proposal().Demand().Source
	a := captiongw.Execution{Dial: f.data, Voice: pcm(source), Model: captiongw.LocalModel{Tenant: ten, Profile: "live"}}
	checkCaptions(t, p.run(t, a, captiongw.Execution{Receive: recv}), source)
	p.close()
	f.drained()
	// 授权撤销后只能继续用原本有权限的路线。
	f.rev.Revoke(send.IDs()[0], send.NotAfter())
	supply.Speaker.SendVoice = false
	recv = f.open(f.b, f.issue(f.route, f.b))
	p = f.agree(need, supply, routing.Game)
	if p.b.Proposal().Service.RelayAllowed {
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
			supply := captiongw.Supply{Track: "mic", Speaker: routing.Speaker{SendVoice: true}, TranslationToken: o.Token}
			need := captiongw.Need{Language: "en", Listener: routing.Listener{Receive: true}}
			p := f.agree(need, supply, routing.Translate)
			src := p.a.Proposal().Demand().Source
			done := make(chan error, 1)
			go func() { done <- p.a.Run(captiongw.Execution{Voice: pcm(src), Dial: f.data}) }()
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
	need := captiongw.Need{Language: "en", Listener: routing.Listener{GameTrack: "a", GameDelay: known(50), Model: local(30), Receive: true}}
	need.Listener.Observed = routing.Samples{
		Relay:     routing.Timing{First: known(20), Final: known(110)},
		Translate: routing.Timing{First: known(20), Final: known(70)},
	}
	o, _ := f.translation(routing.Service)
	supply := captiongw.Supply{Track: "a", Speaker: routing.Speaker{Model: local(200), SendCaptions: true, SendVoice: true}, RelayToken: f.issue(f.route, f.a).String(), TranslationToken: o.Token}
	for _, want := range []string{routing.Translate, routing.Relay, routing.Game} {
		link := f.open(f.b, f.issue(f.route, f.b))
		p := f.agree(need, supply, want)
		d, _ := p.a.Proposal().Decision()
		if want != routing.Game && d.Paths[d.Index].Timing.First.Basis != routing.Measured {
			t.Fatal(d)
		}
		p.close()
		link.Close()
		f.drained()
		if want == routing.Translate {
			supply.Speaker.SendVoice = false
		} else {
			supply.Speaker.SendCaptions = false
		}
	}
}

func TestPlanDoesNotMisreportSpentQuotaAsMissingConsent(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "ok")
	f.planning(false, ten, servicePolicy())
	need := captiongw.Need{Language: "en", Listener: routing.Listener{Receive: true}}
	o, _ := f.translation(routing.Service)
	supply := captiongw.Supply{Track: "a", Speaker: routing.Speaker{SendVoice: true}, TranslationToken: o.Token}
	b := f.open(f.b, f.issue(f.route, f.b))
	first := f.agree(need, supply, routing.Translate)
	src := first.a.Proposal().Demand().Source
	checkCaptions(t, first.run(t, captiongw.Execution{Voice: pcm(src), Dial: f.data}, captiongw.Execution{Receive: b}), src)
	first.close()
	f.drained()
	// 第二次只有本机获准的模型还可用，即使上次代译的计时更快。
	need.Listener.GameTrack = "a"
	need.Listener.Model = local(500)
	need.Listener.GameDelay = known(100)
	need.Listener.Observed.Translate = routing.Timing{First: known(20), Final: known(50)}
	b = f.open(f.b, f.issue(f.route, f.b))
	second := f.agree(need, supply, routing.Game)
	so := second.a.Proposal().Service
	if !so.TranslationAllowed || !so.AtLimit || !so.Elapsed.First.Known() || !so.Elapsed.Final.Known() {
		t.Fatal(so)
	}
	d, err := second.b.Proposal().Decision()
	if err != nil {
		t.Fatal(err)
	}
	var reason string
	for _, path := range d.Paths {
		if path.ID == routing.Translate {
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
	p := f.agree(captiongw.Need{Language: "en", Listener: routing.Listener{Receive: true}}, captiongw.Supply{Track: "mic", Speaker: routing.Speaker{SendVoice: true}, TranslationToken: o.Token}, routing.Translate)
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
	err := p.a.Run(captiongw.Execution{Voice: pcm(p.a.Proposal().Demand().Source), Dial: f.data})
	if err == nil || len(ten.Sessions()) != 0 {
		t.Fatal("started after revocation")
	}
}
