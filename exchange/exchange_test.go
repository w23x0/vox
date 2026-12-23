package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
	"github.com/w23x0/Vox/stream/streamws"
)

// 一个最小的服务：认账号名，也认一次性邀请。exchange 不知道这两种做法的存在。
type service struct {
	*testing.T
	ctx  context.Context
	id   *stream.Identity
	node *nodegw.Server
	hub  *Server
	url  string

	mu      sync.Mutex
	invites map[string]string
	banned  map[string]bool
	allow   func(Ask) (Access, bool)
	dials   atomic.Int32
}

func newDevice(t testing.TB) *stream.Identity {
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newService(t *testing.T) *service {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	s := &service{T: t, ctx: ctx, id: newDevice(t), invites: map[string]string{"k7": "卡尔"}, banned: map[string]bool{},
		allow: func(Ask) (Access, bool) { return Access{Relay: true}, true }}
	s.hub = &Server{Identity: s.id, Enter: s.enter, Allow: func(a Ask) (Access, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.allow(a)
	}}
	s.node = &nodegw.Server{Identity: s.id, Enter: s.hub.ServeEnter, Session: s.hub.ServeSession, Flow: s.hub.ServeFlow, Admit: func(c node.Caller, _ node.Request) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.banned[c.ID] {
			return errors.New("已请出")
		}
		return nil
	}}
	web := httptest.NewServer(nodegw.Handler(s.node))
	t.Cleanup(web.Close)
	s.url = "ws" + strings.TrimPrefix(web.URL, "http")
	// 每个测试结束时，服务里不能留下任何东西。
	t.Cleanup(func() {
		cancel()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			s.hub.mu.Lock()
			m, r, g := len(s.hub.members), len(s.hub.matches), len(s.hub.groups)
			s.hub.mu.Unlock()
			if m+r+g == 0 && len(s.node.Active()) == 0 {
				return
			}
			if time.Now().After(end) {
				t.Errorf("服务有遗留：成员 %d，内容 %d，上传 %d，连接 %d", m, r, g, len(s.node.Active()))
				return
			}
		}
	})
	return s
}

func (s *service) enter(_ context.Context, _ string, raw json.RawMessage) (Admission, error) {
	var c struct{ Login, Invite string }
	if json.Unmarshal(raw, &c) != nil {
		return Admission{}, errors.New("看不懂")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	who := c.Login
	if c.Invite != "" {
		who = s.invites[c.Invite]
		delete(s.invites, c.Invite)
	}
	if who == "" {
		return Admission{}, errors.New("不认识")
	}
	return Admission{Ticket{"tonight", who}, time.Now().Add(time.Hour)}, nil
}

func (s *service) rule(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *service) dial(ctx context.Context) (stream.Conn, error) {
	s.dials.Add(1)
	return streamws.Dial(ctx, s.url)
}

func (s *service) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

type guest struct {
	*service
	opt Options
	s   *Session
}

func (s *service) guest(credential string, change ...func(*Options)) *guest {
	s.Helper()
	g := &guest{service: s, opt: Options{Dial: s.dial, Identity: newDevice(s.T)}}
	for _, c := range change {
		c(&g.opt)
	}
	var err error
	g.opt.Token, err = Enter(s.ctx, s.dial, g.opt.Identity, s.id.ID(), json.RawMessage(credential))
	s.must(err)
	g.join()
	return g
}

func (g *guest) join() {
	g.Helper()
	var err error
	g.s, err = Join(g.ctx, g.opt)
	g.must(err)
	g.Cleanup(g.s.Close)
}

func (g *guest) id() string { return g.s.ID() }

// next 等下一件属于某份内容的事，在场通知略过。
func (g *guest) next(kind Kind) Event {
	g.Helper()
	for {
		e, err := g.s.Recv(g.ctx)
		if err == nil && (e.Kind == Present || e.Kind == Left) && kind != Present && kind != Left {
			continue
		}
		if err != nil || e.Kind != kind {
			g.Fatalf("等 %s，得到 %s（%s）%v", kind, e.Kind, e.Reason, err)
		}
		return e
	}
}

func (g *guest) ended(id, reason string) {
	g.Helper()
	if e := g.next(Ended); e.ID != id || e.Reason != reason {
		g.Fatalf("等 %s %s，得到 %s %s", id, reason, e.ID, e.Reason)
	}
}

func captions(lang string) routing.Info { return routing.Info{Kind: routing.Captions, Language: lang} }

func line(text string) contract.Frame {
	b, _ := json.Marshal(contract.Caption{Role: contract.CaptionTarget, ID: "1", Text: text, Final: true})
	return contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}
}

func (g *guest) offers(info ...routing.Info) *guest {
	g.Helper()
	have := []Have{{Track: "mic", Info: info}}
	g.must(g.s.Have(g.ctx, have...))
	// 等服务记下再继续。真实的使用方是看到 Present 才去要，测试里直接要会赶在前头。
	for {
		g.hub.mu.Lock()
		m := g.hub.members[seat{g.s.Ticket().Session, g.id()}]
		ok := m != nil && reflect.DeepEqual(m.have, have)
		g.hub.mu.Unlock()
		if ok {
			return g
		}
		g.must(g.ctx.Err())
		time.Sleep(time.Millisecond)
	}
}

// ask 走完一次要内容的全过程。
func (g *guest) ask(from *guest, info routing.Info, src Source) (got, gave Event) {
	g.Helper()
	id, err := g.s.Want(g.ctx, Want{From: from.id(), Track: "mic", Info: info})
	g.must(err)
	w := from.next(Wanted)
	if w.ID != id || w.Peer != g.id() || w.Want.Info != info {
		g.Fatalf("给的一方看到的不对 %+v", w)
	}
	g.must(from.s.Give(id, src))
	return g.next(Started), from.next(Started)
}

func (g *guest) reads(in *In, text string) {
	g.Helper()
	f, err := in.Recv(g.ctx)
	if err != nil || string(f.Data) != string(line(text).Data) {
		g.Fatalf("等 %q，得到 %q %v", text, f.Data, err)
	}
}

func (g *guest) says(out *Out, text string) {
	g.Helper()
	g.must(out.Send(g.ctx, line(text)))
}

func (g *guest) stops(in *In) {
	g.Helper()
	if _, err := in.Recv(g.ctx); err == nil || err == io.EOF || g.ctx.Err() != nil {
		g.Fatalf("没有断开 %v", err)
	}
}

// 三个人先后进来，各要各的语言，其中一个中途换语言，再有人被请出去。没有人需要重连。
func TestThreePeople(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	if e := bob.next(Present); len(e.Peers) != 1 || e.Peers[0].Name != "安" || len(e.Peers[0].Have) != 1 || e.Peers[0].Have[0].Track != "mic" {
		t.Fatalf("后来的人看不到谁在、能给什么 %+v", e.Peers)
	}
	if e := ann.next(Present); e.Peers[0].Name != "鲍勃" || e.Peers[0].ID != bob.id() {
		t.Fatalf("先来的人不知道来了谁 %+v", e.Peers)
	}
	b1, a1 := bob.ask(ann, captions("en"), Source{})
	ann.says(a1.Out, "one")
	bob.reads(b1.In, "one")

	carl := s.guest(`{"invite":"k7"}`)
	if e := carl.next(Present); len(e.Peers) != 2 {
		t.Fatalf("名单不全 %+v", e.Peers)
	}
	before := s.dials.Load()
	c1, a2 := carl.ask(ann, captions("en"), Source{})
	if a2.Out != a1.Out || s.dials.Load() != before+1 {
		t.Fatal("同样的内容没有共用一次上传")
	}
	ann.says(a1.Out, "two")
	bob.reads(b1.In, "two")
	carl.reads(c1.In, "two")

	// 鲍勃换成日语，卡尔的英文不受影响。
	s.must(bob.s.Drop(s.ctx, b1.ID))
	bob.ended(b1.ID, Cancelled)
	ann.ended(b1.ID, Cancelled)
	bob.stops(b1.In)
	b2, a3 := bob.ask(ann, captions("ja"), Source{})
	if a3.Out == a1.Out {
		t.Fatal("换了语言还在共用英文")
	}
	ann.says(a3.Out, "さん")
	ann.says(a1.Out, "three")
	bob.reads(b2.In, "さん")
	carl.reads(c1.In, "three")

	// 服务请走卡尔。他立即断开，拿着旧凭证也回不来，其他人照常。
	s.rule(func() { s.banned[carl.id()] = true })
	s.node.Recheck()
	carl.stops(c1.In)
	ann.ended(c1.ID, Offline)
	if e := bob.next(Left); e.Peers[0].ID != carl.id() {
		t.Fatal(e)
	}
	<-a1.Out.Done() // 没有人要英文了
	if err := a1.Out.Send(s.ctx, line("没人听")); err == nil {
		t.Fatal("没有人收还能写")
	}
	ann.says(a3.Out, "よん")
	bob.reads(b2.In, "よん")
	if x, err := Join(s.ctx, carl.opt); !errors.Is(err, node.ErrDenied) {
		if err == nil {
			x.Close()
		}
		t.Fatalf("请走的人又进来了 %v", err)
	}

	// 给完以后，收的人读到结尾，双方都是正常结束。
	ann.says(a3.Out, "完")
	if _, err := a3.Out.End(s.ctx); err != nil {
		t.Fatal(err)
	}
	bob.reads(b2.In, "完")
	if _, err := b2.In.Recv(s.ctx); err != io.EOF {
		t.Fatal(err)
	}
	ann.ended(b2.ID, Finished)
	bob.ended(b2.ID, Finished)
}

// 不让进、不让要、给不了的都当场拒绝，凭证挪给别的设备或别的用途也没用。
func TestRefusals(t *testing.T) {
	t.Parallel()
	s := newService(t)
	stranger := newDevice(t)
	for _, c := range []string{`{"invite":"没有"}`, `[]`, `"` + strings.Repeat("x", node.MaxCredential) + `"`} {
		if _, err := Enter(s.ctx, s.dial, stranger, s.id.ID(), json.RawMessage(c)); err == nil {
			t.Fatalf("放进了 %.20s", c)
		}
	}
	if _, err := Enter(s.ctx, s.dial, stranger, newDevice(t).ID(), json.RawMessage(`{"login":"安"}`)); err == nil {
		t.Fatal("没认出连的是另一个节点")
	}
	carl := s.guest(`{"invite":"k7"}`)
	if _, err := Enter(s.ctx, s.dial, stranger, s.id.ID(), json.RawMessage(`{"invite":"k7"}`)); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("用过的邀请还能用 %v", err)
	}
	if x, err := Join(s.ctx, Options{Dial: s.dial, Identity: stranger, Token: carl.opt.Token}); !errors.Is(err, stream.ErrHolder) {
		if err == nil {
			x.Close()
		}
		t.Fatalf("别的设备用了这张凭证 %v", err)
	}

	ann := s.guest(`{"login":"安"}`)
	refused := func(from string, info routing.Info, reason string) {
		t.Helper()
		id, err := carl.s.Want(s.ctx, Want{From: from, Track: "mic", Info: info})
		s.must(err)
		carl.ended(id, reason)
	}
	refused(stranger.ID(), captions("en"), Offline)
	refused(ann.id(), captions("en"), Unavailable)
	ann.offers(captions("en"))
	refused(ann.id(), captions("fr"), Unavailable)
	refused(ann.id(), routing.Info{Kind: routing.Voice}, Unavailable)
	s.rule(func() { s.allow = func(a Ask) (Access, bool) { return Access{Relay: true}, a.To != carl.id() } })
	refused(ann.id(), captions("en"), Denied)
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{}, true } })
	refused(ann.id(), captions("en"), Denied) // 准许却没有任何走法
	for _, w := range []Want{{}, {From: carl.id(), Track: "mic", Info: captions("en")}, {From: ann.id(), Track: "a b", Info: captions("en")}, {From: ann.id(), Track: "mic", Info: routing.Info{Kind: 99}}} {
		if _, err := carl.s.Want(s.ctx, w); err == nil {
			t.Fatalf("接受了 %+v", w)
		}
	}

	// 对方考虑期间规则变了，答应了也不给。
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Relay: true}, true } })
	id, err := carl.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("en")})
	s.must(err)
	ann.next(Wanted)
	if err := ann.s.Give(id, Source{Rate: 16000}); err == nil {
		t.Fatal("字幕不该有采样率")
	}
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{}, false } })
	s.must(ann.s.Give(id, Source{}))
	carl.ended(id, Denied)
	ann.ended(id, Denied)

	// 不想给就直接拒绝，对方不用等。
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Relay: true}, true } })
	id, err = carl.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("en")})
	s.must(err)
	ann.next(Wanted)
	s.must(ann.s.Drop(s.ctx, id))
	carl.ended(id, Cancelled)

	// 数据连接的凭证只属于那台设备和那一份内容。
	open := func(who *stream.Identity, op, token string) error {
		c, err := s.dial(s.ctx)
		s.must(err)
		call, err := node.Open(s.ctx, c, node.DialOptions{Identity: who, Token: token}, node.Request{Op: op})
		if err == nil {
			call.Close()
		}
		return err
	}
	forged, err := issue(s.id, stranger.ID(), time.Now().Add(time.Hour), stream.RightFlow, "down/"+id)
	s.must(err)
	for what, err := range map[string]error{
		"会话凭证收内容": open(carl.opt.Identity, node.OpFlow, carl.opt.Token),
		"不存在的内容":  open(stranger, node.OpFlow, forged),
		"内容凭证进会话": open(stranger, node.OpSession, forged),
	} {
		if err == nil {
			t.Fatal(what)
		}
	}
}

// 规则改了或来源不再提供，正在收的那份立即停，其他的不动。
func TestRecheck(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ann := s.guest(`{"login":"安"}`).offers(captions(""), routing.Info{Kind: routing.Text})
	bob := s.guest(`{"login":"鲍勃"}`)
	b1, _ := bob.ask(ann, captions("en"), Source{})
	b2, a2 := bob.ask(ann, routing.Info{Kind: routing.Text}, Source{})
	s.hub.Recheck() // 规则没变，什么都不停
	hello := contract.Frame{Kind: contract.KindText, Codec: contract.CodecText, Data: []byte("你好")}
	if err := a2.Out.Send(s.ctx, line("字幕")); err == nil {
		t.Fatal("文字里混进了字幕")
	}
	s.must(a2.Out.Send(s.ctx, hello))
	if f, err := b2.In.Recv(s.ctx); err != nil || string(f.Data) != "你好" {
		t.Fatal(f, err)
	}
	s.rule(func() {
		s.allow = func(a Ask) (Access, bool) { return Access{Relay: true}, a.Info.Kind != routing.Captions }
	})
	s.hub.Recheck()
	bob.ended(b1.ID, Denied)
	ann.ended(b1.ID, Denied)
	bob.stops(b1.In)
	s.must(a2.Out.Send(s.ctx, hello))
	if _, err := b2.In.Recv(s.ctx); err != nil {
		t.Fatal(err)
	}
	s.must(ann.s.Have(s.ctx))
	bob.ended(b2.ID, Unavailable)
	bob.stops(b2.In)
}

// lateConn 模拟收的一方网络慢：数据连接的回应晚到，这时“已给完”的通知早就到了。
type lateConn struct {
	stream.Conn
	n int
}

func (c *lateConn) Recv(ctx context.Context) ([]byte, error) {
	b, err := c.Conn.Recv(ctx)
	if c.n++; c.n == 2 { // 第一条是挑战，第二条是接受
		time.Sleep(200 * time.Millisecond)
	}
	return b, err
}

// 很短的内容，对方还没接好就已经给完，也要完整收到，先 Started 再 Ended。
func TestShortContentReachesSlowReceiver(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`, func(o *Options) {
		n, dial := 0, o.Dial
		o.Dial = func(ctx context.Context) (stream.Conn, error) {
			c, err := dial(ctx)
			if n++; n > 1 && err == nil { // 第一条是会话，之后的是内容
				c = &lateConn{Conn: c}
			}
			return c, err
		}
	})
	id, err := bob.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("en")})
	s.must(err)
	ann.next(Wanted)
	s.must(ann.s.Give(id, Source{}))
	out := ann.next(Started).Out
	ann.says(out, "就一句")
	_, err = out.End(s.ctx)
	s.must(err)
	ann.ended(id, Finished)
	in := bob.next(Started).In
	bob.reads(in, "就一句")
	if _, err := in.Recv(s.ctx); err != io.EOF {
		t.Fatal("没有正常读完", err)
	}
	bob.ended(id, Finished)
}

// 数据连接断在接通之前，对方却已经给完：要说断了，不能说收完了，也不能没有下文。
func TestReceiverLosesConnectionBeforeStart(t *testing.T) {
	t.Parallel()
	for range 20 {
		s := newService(t)
		ann := s.guest(`{"login":"安"}`).offers(captions(""))
		bob := s.guest(`{"login":"鲍勃"}`, func(o *Options) {
			n, dial := 0, o.Dial
			o.Dial = func(ctx context.Context) (stream.Conn, error) {
				c, err := dial(ctx)
				if n++; n > 1 && err == nil {
					c = &brokenConn{Conn: c}
				}
				return c, err
			}
		})
		id, err := bob.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("en")})
		s.must(err)
		ann.next(Wanted)
		s.must(ann.s.Give(id, Source{}))
		go func() {
			for {
				e, err := ann.s.Recv(s.ctx)
				if err != nil {
					return
				}
				if e.Kind == Started {
					_ = e.Out.Send(s.ctx, line("就一句"))
					_, _ = e.Out.End(s.ctx)
				}
			}
		}()
		if e := bob.next(Ended); e.ID != id || e.Reason == Finished {
			t.Fatalf("没收到内容却说 %s", e.Reason)
		}
	}
}

type brokenConn struct {
	stream.Conn
	n int
}

func (c *brokenConn) Recv(ctx context.Context) ([]byte, error) {
	b, err := c.Conn.Recv(ctx)
	if c.n++; c.n == 2 {
		_ = c.Conn.Close()
		return nil, stream.ErrConnClosed
	}
	return b, err
}

// 断线后凭同一张会话凭证回来，新的连接接替旧的。对方断线时，正在收的停下并说明原因。
func TestRejoin(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	b1, _ := bob.ask(ann, captions("en"), Source{})
	old := ann.s
	ann.join()
	bob.ended(b1.ID, Offline)
	bob.stops(b1.In)
	for {
		if _, err := old.Recv(s.ctx); err != nil {
			break
		}
	}
	ann.offers(captions(""))
	for {
		e, err := bob.s.Recv(s.ctx)
		s.must(err)
		if e.Kind == Present && len(e.Peers[0].Have) != 0 {
			break
		}
	}
	b2, a2 := bob.ask(ann, captions("en"), Source{})
	ann.says(a2.Out, "回来了")
	bob.reads(b2.In, "回来了")
	ann.s.Close()
	bob.ended(b2.ID, Offline)
	bob.stops(b2.In)
}

// 有人一直不读，只断开他，别人照常收。
func TestSlowReader(t *testing.T) {
	t.Parallel()
	s := newService(t)
	info := routing.Info{Kind: routing.Text}
	ann := s.guest(`{"login":"安"}`).offers(info)
	bob := s.guest(`{"login":"鲍勃"}`)
	carl := s.guest(`{"invite":"k7"}`)
	b, a := bob.ask(ann, info, Source{})
	c, _ := carl.ask(ann, info, Source{})
	got := make(chan int, 1)
	go func() {
		n := 0
		for {
			if _, err := b.In.Recv(s.ctx); err != nil {
				got <- n
				return
			}
			n++
		}
	}()
	big := contract.Frame{Kind: contract.KindText, Codec: contract.CodecText, Data: []byte(strings.Repeat("长", 20000))}
	const total = 700
	for range total {
		s.must(a.Out.Send(s.ctx, big))
		time.Sleep(200 * time.Microsecond)
	}
	carl.ended(c.ID, Limited)
	if _, err := a.Out.End(s.ctx); err != nil {
		t.Fatal(err)
	}
	if n := <-got; n != total {
		t.Fatalf("快的一方少收了 %d", total-n)
	}
}

// ---- 直连

func loopback(o *Options) {
	o.Direct = &streamrtc.Config{Settings: func(e *webrtc.SettingEngine) {
		e.SetIncludeLoopbackCandidate(true)
		e.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	}}
}

// 服务只转交连接信息，正文两台设备直接传。第二份内容用已有的链路。
func TestDirect(t *testing.T) {
	t.Parallel()
	s := newService(t)
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Direct: true}, true } })
	ann := s.guest(`{"login":"安"}`, loopback).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`, loopback)
	before := s.dials.Load()
	zero := routing.Delay{Basis: routing.Measured}
	b1, a1 := bob.ask(ann, captions("en"), Source{Elapsed: routing.Timing{First: zero, Final: zero}})
	if b1.Road != Direct || a1.Road != Direct || !b1.Timing.First.Known() || b1.Timing != a1.Timing {
		t.Fatalf("%+v %+v", b1, a1)
	}
	ann.says(a1.Out, "one")
	bob.reads(b1.In, "one")
	b2, a2 := bob.ask(ann, captions("ja"), Source{})
	ann.says(a2.Out, "に")
	bob.reads(b2.In, "に")
	if n := s.dials.Load() - before; n != 0 {
		t.Fatalf("直连还向服务开了 %d 条连接", n)
	}
	p := ann.s.direct.peer(bob.id())
	if !alive(p.out) || alive(p.in) {
		t.Fatal("没有共用一条链路")
	}
}

// 直连给完要等收的一方读完；规则改了、一方不要了，也立即停。
func TestDirectEnds(t *testing.T) {
	t.Parallel()
	s := newService(t)
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Direct: true}, true } })
	ann := s.guest(`{"login":"安"}`, loopback).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`, loopback)
	b, a := bob.ask(ann, captions("en"), Source{})
	for i := range 50 {
		ann.says(a.Out, fmt.Sprint(i))
	}
	ending := make(chan error, 1)
	go func() { _, err := a.Out.End(s.ctx); ending <- err }()
	for i := range 50 {
		bob.reads(b.In, fmt.Sprint(i))
	}
	if _, err := b.In.Recv(s.ctx); err != io.EOF {
		t.Fatal(err)
	}
	s.must(<-ending)
	bob.ended(b.ID, Finished)
	ann.ended(b.ID, Finished)

	b, a = bob.ask(ann, captions("en"), Source{})
	s.must(bob.s.Drop(s.ctx, b.ID))
	ann.ended(b.ID, Cancelled)
	bob.ended(b.ID, Cancelled)
	<-a.Out.Done()

	b, a = bob.ask(ann, captions("en"), Source{})
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{}, false } })
	s.hub.Recheck()
	ann.ended(b.ID, Denied)
	bob.ended(b.ID, Denied)
	bob.stops(b.In)
	<-a.Out.Done()
}

// 有一方不愿直连，或直连不通时走中转；只准直连时说明走不通。
func TestDirectFallback(t *testing.T) {
	t.Parallel()
	s := newService(t)
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Relay: true, Direct: true}, true } })
	ann := s.guest(`{"login":"安"}`, loopback).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	b, a := bob.ask(ann, captions("en"), Source{})
	if a.Road != Relay || b.Road != Relay || a.Why == "" {
		t.Fatalf("%+v", a)
	}
	ann.says(a.Out, "one")
	bob.reads(b.In, "one")

	// 卡尔愿意，但没有能通的地址。
	carl := s.guest(`{"invite":"k7"}`, func(o *Options) {
		o.Direct = &streamrtc.Config{Settings: func(e *webrtc.SettingEngine) { e.SetIPFilter(func(net.IP) bool { return false }) }}
	})
	start := time.Now()
	c, a2 := carl.ask(ann, captions("en"), Source{})
	if c.Road != Relay || a2.Out != a.Out {
		t.Fatalf("%+v", c)
	}
	first := time.Since(start)
	start = time.Now()
	carl.ask(ann, captions("ja"), Source{})
	if again := time.Since(start); again > first/2 {
		t.Fatalf("连不通的又等了一遍：%v，第一次 %v", again, first)
	}
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Direct: true}, true } })
	id, err := bob.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("fr")})
	s.must(err)
	ann.next(Wanted)
	s.must(ann.s.Give(id, Source{}))
	bob.ended(id, Unreachable)
	ann.ended(id, Unreachable)
}

// 同一份内容，一个人直连、一个人中转，只写一次。
func TestMixedRoads(t *testing.T) {
	t.Parallel()
	s := newService(t)
	var bobID string
	s.rule(func() {
		s.allow = func(a Ask) (Access, bool) { return Access{Relay: a.To != bobID, Direct: a.To == bobID}, true }
	})
	ann := s.guest(`{"login":"安"}`, loopback).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`, loopback)
	s.rule(func() { bobID = bob.id() })
	carl := s.guest(`{"invite":"k7"}`)
	b, a := bob.ask(ann, captions("en"), Source{})
	c, a2 := carl.ask(ann, captions("en"), Source{})
	if a.Out != a2.Out || b.Road != Direct || c.Road != Relay {
		t.Fatal(b.Road, c.Road)
	}
	ann.says(a.Out, "one")
	bob.reads(b.In, "one")
	carl.reads(c.In, "one")
	s.must(carl.s.Drop(s.ctx, c.ID))
	ann.ended(c.ID, Cancelled)
	ann.says(a.Out, "two")
	bob.reads(b.In, "two")
}

// ---- 服务处理

type fakeProcessor struct {
	calls  atomic.Int32
	active atomic.Int32
	full   atomic.Bool
	fail   error
}

func (p *fakeProcessor) Inspect(j Job) (int, routing.Timing, error) {
	if j.Process.Model != "live" {
		return 0, routing.Timing{}, node.ErrNoRoute
	}
	d := routing.Delay{Duration: 300 * time.Millisecond, Basis: routing.Estimated}
	if p.full.Load() || p.active.Load() > 0 {
		return 16000, routing.Timing{}, node.ErrLimit
	}
	return 16000, routing.Timing{First: d, Final: d}, nil
}

func (p *fakeProcessor) Serve(ctx context.Context, sc *node.ServerConn, j Job, put func(context.Context, contract.Frame) error) (*contract.Usage, error) {
	p.calls.Add(1)
	p.active.Add(1)
	defer p.active.Add(-1)
	usage := &contract.Usage{Requests: 1}
	reply, _ := json.Marshal(UploadOffer{Audio: contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1}})
	if err := sc.Welcome(ctx, node.Welcome{Talk: reply}); err != nil {
		return nil, err
	}
	in := make(chan node.TalkMsg)
	go func() {
		defer close(in)
		for {
			m, err := sc.Talk().Recv(context.Background())
			if err != nil {
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		var m node.TalkMsg
		select {
		case <-ctx.Done():
			return usage, ctx.Err()
		case got, ok := <-in:
			if !ok {
				return usage, node.ErrClosed
			}
			m = got
		}
		if m.End {
			return usage, p.fail
		}
		usage.InputTokens++
		if err := put(ctx, line(fmt.Sprintf("%s %d", j.Output.Language, usage.InputTokens))); err != nil {
			return usage, err
		}
	}
}

func processing(s *service) *fakeProcessor {
	p := &fakeProcessor{}
	s.hub.Processor = p
	x := &Process{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}
	s.rule(func() { s.allow = func(Ask) (Access, bool) { return Access{Process: x}, true } })
	return p
}

var pcm = contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2, 3, 4}}

// 说话的人答应之前就知道用什么模型、谁付费。两个人要同一份只处理一次，用量只告诉说话的人。
func TestProcess(t *testing.T) {
	t.Parallel()
	s := newService(t)
	p := processing(s)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	carl := s.guest(`{"invite":"k7"}`)
	id, err := bob.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("en")})
	s.must(err)
	w := ann.next(Wanted)
	if w.Process == nil || w.Process.Model != "live" || w.Process.Payment != routing.Service || w.Rate != 16000 {
		t.Fatalf("%+v", w)
	}
	if err := ann.s.Give(id, Source{Rate: 48000}); err == nil {
		t.Fatal("采样率不对也收下了")
	}
	zero := routing.Delay{Basis: routing.Measured}
	s.must(ann.s.Give(id, Source{Rate: 16000, Elapsed: routing.Timing{First: zero, Final: zero}}))
	b, a := bob.next(Started), ann.next(Started)
	if a.Out.Info().Kind != routing.Voice || b.Timing.First.Duration < 300*time.Millisecond || b.Rate != 0 {
		t.Fatalf("%+v", b)
	}
	s.must(a.Out.Send(s.ctx, pcm))
	bob.reads(b.In, "en 1")
	// 名额已满，但已经在处理的同一份还能多一个人收，另一种语言不行。
	c, a2 := carl.ask(ann, captions("en"), Source{Rate: 16000})
	if a2.Out != a.Out {
		t.Fatal("没有共用")
	}
	id, err = carl.s.Want(s.ctx, Want{From: ann.id(), Track: "mic", Info: captions("ja")})
	s.must(err)
	carl.ended(id, Limited)
	s.must(a.Out.Send(s.ctx, pcm))
	bob.reads(b.In, "en 2")
	carl.reads(c.In, "en 2")
	type result struct {
		u   *contract.Usage
		err error
	}
	ending := make(chan result, 1)
	go func() { u, err := a.Out.End(s.ctx); ending <- result{u, err} }()
	for _, in := range []*In{b.In, c.In} {
		if _, err := in.Recv(s.ctx); err != io.EOF {
			t.Fatal(err)
		}
	}
	if r := <-ending; r.err != nil || r.u == nil || r.u.InputTokens != 2 || p.calls.Load() != 1 {
		t.Fatalf("%+v %v", r.u, r.err)
	}
}

// 最后一个人离开就停止处理，说话的人仍拿得到已经花掉的用量。出错的原因也只告诉他。
func TestProcessStops(t *testing.T) {
	t.Parallel()
	s := newService(t)
	p := processing(s)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	b, a := bob.ask(ann, captions("en"), Source{Rate: 16000})
	s.must(a.Out.Send(s.ctx, pcm))
	bob.reads(b.In, "en 1")
	s.must(bob.s.Drop(s.ctx, b.ID))
	<-a.Out.Done()
	if u, err := a.Out.Result(); u == nil || u.InputTokens != 1 || err == nil {
		t.Fatalf("%+v %v", u, err)
	}
	if p.active.Load() != 0 {
		t.Fatal("没有人要了还在处理")
	}
	bob.ended(b.ID, Cancelled)
	ann.ended(b.ID, Cancelled)

	p.fail = &contract.UpstreamError{Class: contract.UpstreamAuth, Message: "服务商拒绝"}
	b, a = bob.ask(ann, captions("en"), Source{Rate: 16000})
	s.must(a.Out.Send(s.ctx, pcm))
	bob.reads(b.In, "en 1")
	_, err := a.Out.End(s.ctx)
	var ue *contract.UpstreamError
	if !errors.As(err, &ue) || ue.Class != contract.UpstreamAuth {
		t.Fatal(err)
	}
	bob.ended(b.ID, Failed)
	if _, err := b.In.Recv(s.ctx); err == nil || strings.Contains(err.Error(), "服务商") {
		t.Fatalf("收的人看到了别人的模型错误 %v", err)
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	for _, h := range [][]Have{{{}}, {{Track: "a"}}, {{Track: "a", Info: []routing.Info{captions("en")}}, {Track: "a", Info: []routing.Info{captions("en")}}}, {{Track: "a", Info: []routing.Info{captions("EN")}}}} {
		if validHave(h) {
			t.Fatalf("%+v", h)
		}
	}
	if validLabel("a\u202eb") || validLabel("a\nb") || !validLabel("鲍勃") {
		t.Fatal("名字检查不对")
	}
	id := newDevice(t)
	if _, err := (Ticket{Session: "a b"}).Issue(id, newDevice(t).ID(), time.Now().Add(time.Hour)); err == nil {
		t.Fatal("会话名不对也签了")
	}
	tok, err := Ticket{"s", "鲍/勃"}.Issue(id, newDevice(t).ID(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := stream.ParseToken(tok)
	g, err := parsed.Verify(parsed.Addr(), stream.RightSession, stream.VerifyOptions{})
	if got, terr := TicketOf(g); err != nil || terr != nil || got != (Ticket{"s", "鲍/勃"}) {
		t.Fatal(got, err, terr)
	}
	if !slices.Equal([]error{reasonError(Finished)}, []error{nil}) {
		t.Fatal("正常结束不是错误")
	}
}

func TestAddress(t *testing.T) {
	t.Parallel()
	id := newDevice(t).ID()
	for _, s := range []string{"wss://a.example/v1/node#" + id, " ws://127.0.0.1:8787/v1/node#" + id + "\n", "ws://localhost/v1/node#" + id} {
		a, err := ParseAddress(s)
		if err != nil || a.Server != id || a.String() != strings.TrimSpace(s) {
			t.Error(a, err)
		}
	}
	for _, s := range []string{"", "ws://a.example/v1/node#" + id, "wss://a.example/v1/node", "wss://a.example/v1/node#x", "wss://u:p@a.example/#" + id, "wss://a.example/?t=1#" + id, "https://a.example/#" + id} {
		if _, err := ParseAddress(s); err == nil {
			t.Error("接受了", s)
		}
	}
}

// 给两个人的来源不同，即使他们要的一样也不能串。
func TestDifferentSources(t *testing.T) {
	t.Parallel()
	s := newService(t)
	ann := s.guest(`{"login":"安"}`).offers(captions(""))
	bob := s.guest(`{"login":"鲍勃"}`)
	carl := s.guest(`{"invite":"k7"}`)
	b, a1 := bob.ask(ann, captions("en"), Source{Stream: "mic"})
	c, a2 := carl.ask(ann, captions("en"), Source{Stream: "game"})
	if a1.Out == a2.Out {
		t.Fatal("两个来源共用了一份")
	}
	ann.says(a1.Out, "麦克风")
	ann.says(a2.Out, "游戏")
	bob.reads(b.In, "麦克风")
	carl.reads(c.In, "游戏")
}
