package flowgw_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 一个最小的服务：认账号名，也认一次性邀请。底座不知道这两种做法的存在。
type party struct {
	*testing.T
	ctx    context.Context
	id     *stream.Identity
	node   *nodegw.Server
	broker *flowgw.Server
	url    string

	mu      sync.Mutex
	invites map[string]string // 邀请码 → 名字，用过就没了
	banned  map[string]bool
	blocked func(flowgw.Ask) bool
	process *flowgw.Transform
}

func identity(t *testing.T) *stream.Identity {
	t.Helper()
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newParty(t *testing.T) *party {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	p := &party{T: t, ctx: ctx, id: identity(t), invites: map[string]string{"k7": "卡尔"}, banned: map[string]bool{}}
	p.node = &nodegw.Server{Identity: p.id, Admit: func(c node.Caller, _ node.Request) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.banned[c.ID] {
			return errors.New("已请出")
		}
		return nil
	}}
	host := &flowgw.Host{Identity: p.id, Enter: p.enter, Allow: func(a flowgw.Ask) (flowgw.Access, bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		return flowgw.Access{Process: p.process}, p.blocked == nil || !p.blocked(a)
	}}
	p.broker = &flowgw.Server{Relay: true, Check: p.node.Check, Host: host}
	p.node.Enter, p.node.Session, p.node.Flow = host.ServeEnter, p.broker.ServeSession, p.broker.ServeFlow
	web := httptest.NewServer(nodegw.Handler(p.node))
	t.Cleanup(web.Close)
	p.url = "ws" + strings.TrimPrefix(web.URL, "http")
	return p
}

func (p *party) enter(_ context.Context, _ string, raw json.RawMessage) (flowgw.Admission, error) {
	var c struct{ Login, Invite string }
	if json.Unmarshal(raw, &c) != nil {
		return flowgw.Admission{}, errors.New("看不懂")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	who := c.Login
	if c.Invite != "" {
		who = p.invites[c.Invite]
		delete(p.invites, c.Invite)
	}
	if who == "" {
		return flowgw.Admission{}, errors.New("不认识")
	}
	return flowgw.Admission{Session: "tonight", Name: who, Until: time.Now().Add(time.Hour)}, nil
}

func (p *party) rule(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *party) must(err error) {
	p.Helper()
	if err != nil {
		p.Fatal(err)
	}
}

type guest struct {
	*party
	id     *stream.Identity
	ticket node.DialOptions
	s      *flowgw.Session
}

func (p *party) dial(ctx context.Context) (stream.Conn, error) { return streamws.Dial(ctx, p.url) }

func (p *party) conn() stream.Conn {
	p.Helper()
	c, err := p.dial(p.ctx)
	p.must(err)
	return c
}

func (p *party) arrive(credential string) *guest {
	p.Helper()
	g := &guest{party: p, id: identity(p.T)}
	var err error
	g.ticket, err = flowgw.Enter(p.ctx, p.conn(), g.id, p.id.ID(), json.RawMessage(credential))
	p.must(err)
	g.join()
	return g
}

func (g *guest) join() {
	g.Helper()
	var err error
	g.s, err = flowgw.Join(g.ctx, g.conn(), g.ticket)
	g.must(err)
	g.Cleanup(func() { g.s.Close() })
}

func (g *guest) next(kind string) flowgw.Event {
	g.Helper()
	e, err := g.s.Recv(g.ctx)
	if err != nil || e.Kind != kind {
		g.Fatalf("等 %s，得到 %s（%s）%v", kind, e.Kind, e.Reason, err)
	}
	return e
}

func (g *guest) sees(kind, who string) flowgw.Peer {
	g.Helper()
	e := g.next(kind)
	if len(e.Peers) != 1 || kind == flowgw.Present && e.Peers[0].Name != who || kind == flowgw.Left && e.Peers[0].ID != who {
		g.Fatalf("等 %s %s，得到 %+v", kind, who, e.Peers)
	}
	return e.Peers[0]
}

func captions(lang string) routing.Info { return routing.Info{Kind: routing.Captions, Language: lang} }

func line(text string) contract.Frame {
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: "1", Text: text, Final: true})
	return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
}

// get 走完一次要内容的全过程，返回接收连接、需求编号，以及来源方拿到的上行。
func (g *guest) get(from *guest, want routing.Info) (*flowgw.Link, string, flowgw.Selection, bool) {
	g.Helper()
	_, err := g.s.Ask(g.ctx, from.id.ID(), "mic", want)
	g.must(err)
	x, err := g.next(flowgw.Granted).Endpoint.Request(g.ctx, g.dial)
	g.must(err)
	e := from.next(flowgw.Requested)
	if e.Demand.Receiver != g.id.ID() || e.Demand.Want != want {
		g.Fatalf("来源方看到的需求不对 %+v", e.Demand)
	}
	y, err := e.Endpoint.Offer(g.ctx, e, routing.Timing{})
	g.must(err)
	g.must(y.Accept(g.ctx, from.next(flowgw.Proposed)))
	g.must(x.Accept(g.ctx, g.next(flowgw.Proposed)))
	ready := from.next(flowgw.Ready)
	up, err := y.Ready(ready)
	g.must(err)
	down, err := x.Ready(g.next(flowgw.Ready))
	g.must(err)
	g.Cleanup(func() { down.Link.Close() })
	return down.Link, x.ID(), up, ready.Shared
}

func (g *guest) reads(l *flowgw.Link, text string) {
	g.Helper()
	f, err := l.Recv(g.ctx)
	if err != nil || string(f.Data) != string(line(text).Data) {
		g.Fatalf("等 %q，得到 %q %v", text, f.Data, err)
	}
}

func (g *guest) upload(up flowgw.Selection) *flowgw.Link {
	g.Helper()
	l, err := flowgw.Open(g.ctx, g.conn(), up.Data)
	g.must(err)
	g.Cleanup(func() { l.Close() })
	return l
}

// 三个人先后进来，各要各的语言，其中一个中途换语言，再有人被请出去。
// 从头到尾没有人重新连接，也没有任何预先签好的收发凭证。
func TestLiveParty(t *testing.T) {
	p := newParty(t)
	ann := p.arrive(`{"login":"安"}`)
	p.must(ann.s.Announce(p.ctx, []flowgw.Track{{ID: "mic", Info: []routing.Info{captions("")}}}))
	bob := p.arrive(`{"login":"鲍勃"}`)
	ann.sees(flowgw.Present, "鲍勃")
	if got := bob.sees(flowgw.Present, "安"); got.ID != ann.id.ID() || len(got.Tracks) != 1 || got.Tracks[0].ID != "mic" {
		t.Fatalf("后来的人看不到对方能给什么 %+v", got)
	}
	bobEN, bobID, up, shared := bob.get(ann, captions("en"))
	if shared {
		t.Fatal("第一个人不该是共用")
	}
	en := ann.upload(up)
	p.must(en.Send(p.ctx, line("one")))
	bob.reads(bobEN, "one")

	// 卡尔凭邀请中途进来，要同样的英文，和鲍勃共用一次上传。
	carl := p.arrive(`{"invite":"k7"}`)
	ann.sees(flowgw.Present, "卡尔")
	bob.sees(flowgw.Present, "卡尔")
	if e := carl.next(flowgw.Present); len(e.Peers) != 2 {
		t.Fatalf("名单不全 %+v", e.Peers)
	}
	carlEN, _, _, shared := carl.get(ann, captions("en"))
	if !shared {
		t.Fatal("同样的内容没有共用")
	}
	p.must(en.Send(p.ctx, line("two")))
	bob.reads(bobEN, "two")
	carl.reads(carlEN, "two")

	// 鲍勃换成日语，卡尔的英文不受影响。
	p.must(bob.s.Cancel(p.ctx, bobID))
	bob.next(flowgw.Ended)
	ann.next(flowgw.Ended)
	bobJA, _, up, shared := bob.get(ann, captions("ja"))
	if shared {
		t.Fatal("换了语言不该共用英文")
	}
	ja := ann.upload(up)
	p.must(ja.Send(p.ctx, line("さん")))
	p.must(en.Send(p.ctx, line("three")))
	bob.reads(bobJA, "さん")
	carl.reads(carlEN, "three")

	// 服务请走卡尔：他立即断开，其他人收到通知，鲍勃继续收。
	p.rule(func() { p.banned[carl.id.ID()] = true })
	p.node.Recheck()
	for {
		if _, err := carl.s.Recv(p.ctx); err != nil {
			break
		}
	}
	bob.sees(flowgw.Left, carl.id.ID())
	if e := ann.next(flowgw.Ended); e.Demand.Receiver != carl.id.ID() {
		t.Fatalf("停错了人 %+v", e.Demand)
	}
	ann.sees(flowgw.Left, carl.id.ID())
	p.must(ja.Send(p.ctx, line("よん")))
	bob.reads(bobJA, "よん")
	if _, err := flowgw.Join(p.ctx, p.conn(), carl.ticket); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("请走的人还能拿旧凭证回来 %v", err)
	}
}

// 不让进的、不让要的、对方给不了的，都在当场拒绝。
func TestLiveRefusals(t *testing.T) {
	p := newParty(t)
	stranger := identity(t)
	for _, c := range []string{`{"invite":"没有"}`, `[]`, `"` + strings.Repeat("x", node.MaxCredential) + `"`} {
		if _, err := flowgw.Enter(p.ctx, p.conn(), stranger, p.id.ID(), json.RawMessage(c)); err == nil {
			t.Fatalf("放进了 %.20s", c)
		}
	}
	if _, err := flowgw.Enter(p.ctx, p.conn(), stranger, identity(t).ID(), json.RawMessage(`{"login":"安"}`)); err == nil {
		t.Fatal("没认出连的是另一个节点")
	}
	carl := p.arrive(`{"invite":"k7"}`)
	if _, err := flowgw.Enter(p.ctx, p.conn(), stranger, p.id.ID(), json.RawMessage(`{"invite":"k7"}`)); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("用过的邀请还能用 %v", err)
	}
	// 会话凭证绑定设备，别人拿到也用不了。
	if s, err := flowgw.Join(p.ctx, p.conn(), node.DialOptions{Identity: stranger, Token: carl.ticket.Token}); err == nil {
		s.Close()
		t.Fatal("别的设备用了这张凭证")
	}

	ann := p.arrive(`{"login":"安"}`)
	carl.sees(flowgw.Present, "安")
	ann.sees(flowgw.Present, "卡尔")
	refused := func(from, track string, want routing.Info, reason string) {
		t.Helper()
		_, err := carl.s.Ask(p.ctx, from, track, want)
		p.must(err)
		if e := carl.next(flowgw.Ended); e.Reason != reason {
			t.Fatalf("想要 %s，得到 %s", reason, e.Reason)
		}
	}
	refused(stranger.ID(), "mic", captions("en"), "offline")
	refused(ann.id.ID(), "mic", captions("en"), "unavailable")
	p.must(ann.s.Announce(p.ctx, []flowgw.Track{{ID: "mic", Info: []routing.Info{captions("en")}}}))
	carl.sees(flowgw.Present, "安")
	refused(ann.id.ID(), "mic", captions("fr"), "unavailable")
	refused(ann.id.ID(), "mic", routing.Info{Kind: routing.Voice}, "unavailable")
	p.rule(func() { p.blocked = func(a flowgw.Ask) bool { return a.To == carl.id.ID() } })
	refused(ann.id.ID(), "mic", captions("en"), "denied")

	// 准许之后、正式提出之前规则又变了，以现在的为准。
	p.rule(func() { p.blocked = nil })
	_, err := carl.s.Ask(p.ctx, ann.id.ID(), "mic", captions("en"))
	p.must(err)
	ep := carl.next(flowgw.Granted).Endpoint
	p.rule(func() { p.blocked = func(flowgw.Ask) bool { return true } })
	x, err := ep.Request(p.ctx, p.dial)
	p.must(err)
	defer x.Close()
	if e := carl.next(flowgw.Ended); e.Reason != "denied" {
		t.Fatal(e.Reason)
	}
}

// 规则改了或来源不再提供，正在收的那份立即停，其他的不动。
func TestLiveRecheck(t *testing.T) {
	p := newParty(t)
	ann := p.arrive(`{"login":"安"}`)
	all := []flowgw.Track{{ID: "mic", Info: []routing.Info{captions(""), {Kind: routing.Text}}}}
	p.must(ann.s.Announce(p.ctx, all))
	bob := p.arrive(`{"login":"鲍勃"}`)
	ann.sees(flowgw.Present, "鲍勃")
	bob.sees(flowgw.Present, "安")
	en, _, _, _ := bob.get(ann, captions("en"))
	text, _, _, _ := bob.get(ann, routing.Info{Kind: routing.Text})

	p.broker.Recheck() // 规则没变，什么都不该停
	p.rule(func() { p.blocked = func(a flowgw.Ask) bool { return a.Topic.Info.Kind == routing.Captions } })
	p.broker.Recheck()
	if e := bob.next(flowgw.Ended); e.Reason != "denied" || e.Demand.Want.Kind != routing.Captions {
		t.Fatalf("%+v", e)
	}
	ann.next(flowgw.Ended)
	if _, err := en.Recv(p.ctx); err == nil || err == io.EOF {
		t.Fatalf("停掉的字幕没有断开 %v", err)
	}

	p.must(ann.s.Announce(p.ctx, nil))
	bob.sees(flowgw.Present, "安")
	if e := bob.next(flowgw.Ended); e.Reason != "unavailable" || e.Demand.Want.Kind != routing.Text {
		t.Fatalf("%+v", e)
	}
	if _, err := text.Recv(p.ctx); err == nil || err == io.EOF {
		t.Fatalf("不再提供的内容没有断开 %v", err)
	}
}

// 服务要自己处理时，来源方在答应之前就看得到用什么模型、谁付费。
func TestLiveProcess(t *testing.T) {
	p := newParty(t)
	proc := &usageProcessor{}
	p.broker.Processor = proc
	p.process = &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}
	ann := p.arrive(`{"login":"安"}`)
	p.must(ann.s.Announce(p.ctx, []flowgw.Track{{ID: "mic", Info: []routing.Info{captions("")}}}))
	bob := p.arrive(`{"login":"鲍勃"}`)
	ann.sees(flowgw.Present, "鲍勃")
	bob.sees(flowgw.Present, "安")
	down, _, up, _ := bob.get(ann, captions("en"))
	if x := up.Permit.Process; x == nil || *x != *p.process {
		t.Fatalf("来源方看不到处理方式 %+v", x)
	}
	call, err := node.Open(p.ctx, p.conn(), up.Data, node.Request{Op: node.OpFlow})
	p.must(err)
	defer call.Close()
	p.must(call.Talk().SendFrame(p.ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}}))
	if f, err := down.Recv(p.ctx); err != nil || f.Codec != contract.CodecCaption || proc.calls.Load() != 1 {
		t.Fatal(f, err)
	}
}

// 断线后凭同一张会话凭证回来，不用再过一次服务。
func TestLiveRejoin(t *testing.T) {
	p := newParty(t)
	ann := p.arrive(`{"login":"安"}`)
	carl := p.arrive(`{"invite":"k7"}`)
	ann.sees(flowgw.Present, "卡尔")
	carl.sees(flowgw.Present, "安")
	carl.s.Close()
	ann.sees(flowgw.Left, carl.id.ID())
	carl.join()
	ann.sees(flowgw.Present, "卡尔")
	carl.sees(flowgw.Present, "安")
}
