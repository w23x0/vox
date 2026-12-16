package flowgw_test

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

type setup struct {
	t          *testing.T
	ctx        context.Context
	srv        *nodegw.Server
	rev        *stream.Revocations
	broker     *flowgw.Server
	a, b, c, d *stream.Identity
	members    map[string]*flowgw.Session
	tokens     map[string]*stream.Token
}

func newSetup(t *testing.T) *setup {
	t.Helper()
	return setupWithTimeout(t, 6*time.Second)
}

func setupWithTimeout(t *testing.T, timeout time.Duration) *setup {
	t.Helper()
	identity := func() *stream.Identity {
		m, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	f := &setup{t: t, ctx: ctx, a: identity(), b: identity(), c: identity(), d: identity(), rev: stream.NewRevocations(), members: make(map[string]*flowgw.Session), tokens: make(map[string]*stream.Token)}
	f.srv = &nodegw.Server{Identity: identity(), Revoked: f.rev.Revoked}
	f.broker = &flowgw.Server{Relay: true, Check: f.srv.Check}
	f.srv.Session = f.broker.ServeSession
	f.srv.Flow = f.broker.ServeFlow
	for _, member := range []*stream.Identity{f.a, f.b, f.c, f.d} {
		var peers []string
		for _, peer := range []*stream.Identity{f.a, f.b, f.c, f.d} {
			if member != peer {
				peers = append(peers, peer.ID())
			}
		}
		tok, err := (flowgw.Membership{Session: "party", Peers: peers}).Issue(f.srv.Identity, member.ID(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		m, err := flowgw.Join(f.ctx, f.dial(), opts(member, tok))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		f.members[member.ID()] = m
		f.tokens[member.ID()] = tok
	}
	return f
}

func opts(id *stream.Identity, t *stream.Token) node.DialOptions {
	return node.DialOptions{Identity: id, Token: t.String()}
}
func (f *setup) dial() stream.Conn {
	c, s := stream.Pipe()
	go func() { _ = f.srv.Serve(f.ctx, s) }()
	return c
}
func (f *setup) member(id *stream.Identity) *flowgw.Session { return f.members[id.ID()] }
func (f *setup) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *setup) topic(info routing.Info) flowgw.Topic {
	return flowgw.Topic{Source: routing.Source{Session: "party", Origin: f.a.ID(), Track: "app", Speaker: "known", Utterance: "42"}, Info: info}
}
func (f *setup) next(id *stream.Identity, kind string) flowgw.Event {
	f.t.Helper()
	e, err := f.member(id).Recv(f.ctx)
	if err != nil || e.Kind != kind {
		f.t.Fatalf("want %s, got %s (%s) %v", kind, e.Kind, e.Reason, err)
	}
	return e
}
func (f *setup) issue(p flowgw.Permit, id *stream.Identity) *stream.Token {
	f.t.Helper()
	tok, err := p.Issue(f.srv.Identity, id.ID(), time.Now().Add(time.Hour))
	f.must(err)
	return tok
}
func (f *setup) open(id *stream.Identity, tok *stream.Token) *flowgw.Link {
	f.t.Helper()
	l, err := flowgw.Open(f.ctx, f.dial(), opts(id, tok))
	f.must(err)
	f.t.Cleanup(func() { l.Close() })
	return l
}
func (f *setup) reader(topic flowgw.Topic, id *stream.Identity) (*flowgw.Link, *stream.Token) {
	f.t.Helper()
	tok := f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, id)
	return f.open(id, tok), tok
}
func (f *setup) publisher(topic flowgw.Topic, ids ...*stream.Identity) *stream.Token {
	f.t.Helper()
	p := flowgw.Permit{Topic: topic, Channel: "up"}
	for _, id := range ids {
		p.Audience = append(p.Audience, id.ID())
	}
	return f.issue(p, f.a)
}
func (f *setup) request(topic flowgw.Topic, b *stream.Identity) flowgw.Request {
	return flowgw.Request{Demand: routing.Demand{Source: topic.Source, Receiver: b.ID(), Want: topic.Info},
		Receive: flowgw.Resources{Channels: []flowgw.Channel{{ID: "down", Peer: f.srv.Identity.ID(), Info: topic.Info}}}}
}
func (f *setup) offer(topic flowgw.Topic, tok *stream.Token) flowgw.Supply {
	return flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{routing.Original(topic.Source, topic.Info)}, Channels: []flowgw.Channel{{ID: "up", Peer: f.srv.Identity.ID(), Info: topic.Info}}}, Tokens: map[string]string{"up": tok.String()}}
}
func (f *setup) propose(a, b *stream.Identity, req flowgw.Request, offer flowgw.Supply) string {
	f.t.Helper()
	id, err := f.member(b).Request(f.ctx, req)
	f.must(err)
	e := f.next(a, flowgw.Requested)
	if e.Demand != req.Demand || e.ID != id {
		f.t.Fatal(e)
	}
	f.must(f.member(a).Offer(f.ctx, id, offer))
	first := f.next(a, flowgw.Proposed)
	second := f.next(b, flowgw.Proposed)
	if first.ID != id || second.ID != id || !reflect.DeepEqual(first.Path, second.Path) || !reflect.DeepEqual(first.Proposal, second.Proposal) {
		f.t.Fatal("different routing proposals")
	}
	return id
}
func (f *setup) agree(a, b *stream.Identity, req flowgw.Request, offer flowgw.Supply) flowgw.Event {
	f.t.Helper()
	id := f.propose(a, b, req, offer)
	f.must(f.member(a).Accept(f.ctx, id))
	f.must(f.member(b).Accept(f.ctx, id))
	e := f.next(a, flowgw.Ready)
	other := f.next(b, flowgw.Ready)
	if e.ID != id || other.ID != id || !reflect.DeepEqual(e.Path, other.Path) {
		f.t.Fatal(e, other)
	}
	return e
}
func (f *setup) check(l *flowgw.Link, want contract.Frame) {
	f.t.Helper()
	got, err := l.Recv(f.ctx)
	if err != nil || !reflect.DeepEqual(got, want) {
		f.t.Fatal(got, err)
	}
}
func (f *setup) end(l *flowgw.Link) {
	f.t.Helper()
	if _, err := l.Recv(f.ctx); err != io.EOF {
		f.t.Fatal(err)
	}
}

func TestOversizeOfferCanBeCorrected(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	f.reader(topic, f.b)
	small := f.offer(topic, f.publisher(topic, f.b))
	id, err := f.member(f.b).Request(f.ctx, f.request(topic, f.b))
	f.must(err)
	f.next(f.a, flowgw.Requested)
	large := small
	for i := range 100 {
		in := routing.Original(topic.Source, topic.Info)
		in.ID = strconv.Itoa(i)
		large.Send.Inputs = append(large.Send.Inputs, in)
	}
	if err := f.member(f.a).Offer(f.ctx, id, large); !errors.Is(err, node.ErrBadRequest) {
		t.Fatalf("oversize offer: %v", err)
	}
	// 大消息在本机被拒，另一端仍在等同一项需求的回应。
	f.must(f.member(f.a).Offer(f.ctx, id, small))
	f.next(f.a, flowgw.Proposed)
	f.next(f.b, flowgw.Proposed)
}

func TestCancelledContextDoesNotConsumeOfferOrVote(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	f.reader(topic, f.b)
	offer := f.offer(topic, f.publisher(topic, f.b))
	id, err := f.member(f.b).Request(f.ctx, f.request(topic, f.b))
	f.must(err)
	f.next(f.a, flowgw.Requested)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	a := f.member(f.a)
	if err := a.Offer(ctx, id, offer); !errors.Is(err, context.Canceled) {
		t.Fatalf("offer with cancelled context: %v", err)
	}
	f.must(a.Offer(f.ctx, id, offer))
	f.next(f.a, flowgw.Proposed)
	f.next(f.b, flowgw.Proposed)
	if err := a.Accept(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("vote with cancelled context: %v", err)
	}
	f.must(a.Accept(f.ctx, id))
	f.must(f.member(f.b).Accept(f.ctx, id))
	f.next(f.a, flowgw.Ready)
	f.next(f.b, flowgw.Ready)
}

func TestRevokedUploadLeavesOtherAuthorizedChannelUsable(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	down, _ := f.reader(topic, f.b)
	revoked := f.publisher(topic, f.b)
	f.rev.Revoke(revoked.IDs()[0], revoked.NotAfter())
	other := f.issue(flowgw.Permit{Topic: topic, Channel: "other", Audience: []string{f.b.ID()}}, f.a)
	offer := f.offer(topic, revoked)
	offer.Send.Channels = append(offer.Send.Channels, flowgw.Channel{ID: "other", Peer: f.srv.Identity.ID(), Info: topic.Info})
	offer.Tokens["other"] = other.String()
	f.agree(f.a, f.b, f.request(topic, f.b), offer)
	up := f.open(f.a, other)
	f.must(up.Send(f.ctx, contract.Text("ok")))
	f.check(down, contract.Text("ok"))
}

func TestOneUploadMultipleRecipientsAndLateJoin(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text, Language: "en"})
	send := f.publisher(topic, f.b, f.c)
	offer := f.offer(topic, send)
	b, rev := f.reader(topic, f.b)
	if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.a, send)); !errors.Is(err, node.ErrDenied) {
		t.Fatal("upstream accepted without votes", err)
	}
	first := f.agree(f.a, f.b, f.request(topic, f.b), offer)
	if first.Shared {
		t.Fatal("first listener marked shared")
	}
	a := f.open(f.a, send)
	f.must(a.Send(f.ctx, contract.Text("first")))
	f.check(b, contract.Text("first"))
	c, _ := f.reader(topic, f.c)
	second := f.agree(f.a, f.c, f.request(topic, f.c), offer)
	if !second.Shared || second.Path.ID() == first.Path.ID() {
		t.Fatal("must share upload but not end-to-end timings")
	}
	if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.a, send)); !errors.Is(err, node.ErrDenied) {
		t.Fatal("second upstream accepted", err)
	}
	f.must(a.Send(f.ctx, contract.Text("both")))
	f.check(b, contract.Text("both"))
	f.check(c, contract.Text("both"))
	f.rev.Revoke(rev.IDs()[0], rev.NotAfter())
	if n := f.srv.Recheck(); n != 1 {
		t.Fatal(n)
	}
	if _, err := b.Recv(f.ctx); !errors.Is(err, stream.ErrRevoked) {
		t.Fatal(err)
	}
	if got := f.next(f.a, flowgw.Ended); got.ID != first.ID {
		t.Fatal(got)
	}
	f.must(a.Send(f.ctx, contract.Text("still here")))
	f.check(c, contract.Text("still here"))
	f.must(a.End(f.ctx))
	f.end(c)
	f.end(a)
	if got := f.next(f.a, flowgw.Ended); got.ID != second.ID || got.Reason != "finished" {
		t.Fatal(got)
	}
}

func TestTwoLanguagesAndMultipleOrigins(t *testing.T) {
	f := newSetup(t)
	en := f.topic(routing.Info{Kind: routing.Text, Language: "en"})
	es := f.topic(routing.Info{Kind: routing.Text, Language: "es"})
	image := f.topic(routing.Info{Kind: routing.Image})
	image.Source.Origin = f.b.ID()
	var links [][2]*flowgw.Link
	for _, x := range []struct {
		a, b  *stream.Identity
		topic flowgw.Topic
	}{{f.a, f.b, en}, {f.a, f.c, es}, {f.b, f.a, image}} {
		b, _ := f.reader(x.topic, x.b)
		send := f.issue(flowgw.Permit{Topic: x.topic, Channel: "up", Audience: []string{x.b.ID()}}, x.a)
		e := f.agree(x.a, x.b, f.request(x.topic, x.b), f.offer(x.topic, send))
		if e.Shared {
			t.Fatal("shared unrelated result")
		}
		links = append(links, [2]*flowgw.Link{f.open(x.a, send), b})
	}
	frames := []contract.Frame{contract.Text("Hello"), contract.Text("Hola"), {Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte{137, 80, 78, 71}}}
	for i, pair := range links {
		f.must(pair[0].Send(f.ctx, frames[i]))
	}
	for i, pair := range links {
		f.check(pair[1], frames[i])
		f.must(pair[0].End(f.ctx))
		f.end(pair[1])
		f.end(pair[0])
	}
}

func TestControlOnlyAndIndependentDemandCancellation(t *testing.T) {
	f := newSetup(t)
	f.broker.Relay = false
	topic := f.topic(routing.Info{Kind: routing.Voice})
	for _, b := range []*stream.Identity{f.b, f.c} {
		direct := flowgw.Channel{Peer: f.a.ID(), ID: "voice", Info: topic.Info}
		req := f.request(topic, b)
		req.Receive.Channels = []flowgw.Channel{direct}
		direct.Peer = b.ID()
		offer := flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{routing.Original(topic.Source, topic.Info)}, Channels: []flowgw.Channel{direct}}}
		e := f.agree(f.a, b, req, offer)
		if len(e.Path.Steps) != 1 || e.Path.Steps[0].(routing.Hop).To != b.ID() {
			t.Fatal(e)
		}
		if b == f.b {
			f.must(f.member(b).Cancel(f.ctx, e.ID))
			if got := f.next(f.a, flowgw.Ended); got.ID != e.ID {
				t.Fatal(got)
			}
		}
	}
	send := f.publisher(topic, f.c)
	if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.a, send)); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := node.Open(f.ctx, f.dial(), opts(f.a, f.tokens[f.a.ID()]), node.Request{Op: node.OpFlow}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal(err)
	}
}

func TestWithdrawBeforeReadingReady(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	b := f.member(f.b)
	a := f.member(f.a)
	direct := flowgw.Channel{Peer: f.a.ID(), ID: "text", Info: topic.Info}
	req := f.request(topic, f.b)
	req.Receive.Channels = []flowgw.Channel{direct}
	direct.Peer = f.b.ID()
	id, err := b.Request(f.ctx, req)
	f.must(err)
	f.next(f.a, flowgw.Requested)
	f.must(a.Offer(f.ctx, id, flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{routing.Original(topic.Source, topic.Info)}, Channels: []flowgw.Channel{direct}}}))
	f.next(f.a, flowgw.Proposed)
	f.next(f.b, flowgw.Proposed)
	f.must(a.Accept(f.ctx, id))
	f.must(b.Accept(f.ctx, id))
	f.next(f.a, flowgw.Ready)
	f.must(b.Cancel(f.ctx, id))
	f.next(f.b, flowgw.Ended)
}

func TestFinishOnlyEndsTheAgreedDirectRequest(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	l, _ := f.reader(topic, f.c)
	tok := f.publisher(topic, f.c)
	through := f.agree(f.a, f.c, f.request(topic, f.c), f.offer(topic, tok))
	a, b := f.member(f.a), f.member(f.b)
	if err := a.Finish(f.ctx, through.ID); !errors.Is(err, node.ErrDenied) {
		t.Fatal(err)
	}
	direct := flowgw.Channel{Peer: f.a.ID(), ID: "direct", Info: topic.Info}
	req := f.request(topic, f.b)
	req.Receive.Channels = []flowgw.Channel{direct}
	direct.Peer = f.b.ID()
	offer := flowgw.Supply{Send: flowgw.Resources{Inputs: []routing.Input{routing.Original(topic.Source, topic.Info)}, Channels: []flowgw.Channel{direct}}}
	e := f.agree(f.a, f.b, req, offer)
	f.must(a.Finish(f.ctx, e.ID))
	f.must(b.Finish(f.ctx, e.ID))
	for _, id := range []*stream.Identity{f.a, f.b} {
		if end := f.next(id, flowgw.Ended); end.ID != e.ID || end.Reason != "finished" {
			t.Fatal(end)
		}
	}
	upload := f.open(f.a, tok)
	last := contract.Text("last")
	f.must(upload.Send(f.ctx, last))
	f.must(upload.End(f.ctx))
	f.check(l, last)
	f.end(l)
}
