package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// inbox 记 B 收到的每一路字。
type inbox struct {
	mu   sync.Mutex
	got  []delivered
	done chan delivered
}

type delivered struct {
	in   nodegw.Inbound
	text string
	err  error
}

func newInbox() *inbox { return &inbox{done: make(chan delivered, 16)} }

func (b *inbox) fn(in nodegw.Inbound) (func(contract.Frame) error, func(error)) {
	var sb strings.Builder
	return func(f contract.Frame) error {
			if f.Kind == contract.KindText {
				sb.WriteString(string(f.Data))
			}
			return nil
		}, func(err error) {
			d := delivered{in: in, text: sb.String(), err: err}
			b.mu.Lock()
			b.got = append(b.got, d)
			b.mu.Unlock()
			b.done <- d
		}
}

func (b *inbox) wait(t *testing.T) delivered {
	t.Helper()
	select {
	case d := <-b.done:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("B 没收到字")
		return delivered{}
	}
}

// node 起一个节点入口：本机 echo，可选收字（inbox）和放行（admit）。
func startNode(t *testing.T, id *stream.Identity, echo string, in *inbox, admit func(vnode.Caller, vnode.Request) error) (string, *nodegw.Server) {
	t.Helper()
	return startNodeWith(t, id, echo, in, admit, nil)
}

// startNodeWith 同 startNode，tweak 可以在开始服务前改节点入口的设置（时钟偏差、限频）。
func startNodeWith(t *testing.T, id *stream.Identity, echo string, in *inbox, admit func(vnode.Caller, vnode.Request) error, tweak func(*nodegw.Server)) (string, *nodegw.Server) {
	t.Helper()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "t", Profiles: map[string]engine.Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(echo)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &nodegw.Server{Tenant: ten, Identity: id, Admit: admit}
	if in != nil {
		srv.Inbox = in.fn
	}
	if tweak != nil {
		tweak(srv)
	}
	h := httptest.NewServer(nodegw.Handler(srv))
	t.Cleanup(h.Close)
	return ws(h.URL), srv
}

func issueFor(t *testing.T, owner *stream.Identity, r stream.Rights, holder *stream.Identity) string {
	t.Helper()
	tok, err := stream.Issue(owner, stream.NodeAddr(owner.PublicKey()), stream.Caveats{Rights: r, NotAfter: time.Now().Add(time.Hour), Holder: holder.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	return tok.String()
}

// deliverWorld：A 说话；R 是 A 借的中继；B 收字（名单里允许 A 送字），B 也借给 A 调。
type deliverWorld struct {
	a, r, b    *stream.Identity
	aPath      string
	rURL, bURL string
	bIn        *inbox
	allowA     func(bool)
	allowSend  func(bool) // 只关掉「可以给我送字」，A 照样能调 B 的模型
	bSrv       *nodegw.Server
	aTen       *engine.Tenant
	recv       contract.Receiver
	recvTokB   string
}

func newDeliverWorld(t *testing.T) *deliverWorld {
	t.Helper()
	dir := t.TempDir()
	w := &deliverWorld{bIn: newInbox()}
	w.a, w.aPath = ident(t, dir, "a")
	w.r, _ = ident(t, dir, "r")
	w.b, _ = ident(t, dir, "b")
	var mu sync.Mutex
	allowed, send := true, true
	w.allowA = func(v bool) { mu.Lock(); allowed = v; mu.Unlock() }
	w.allowSend = func(v bool) { mu.Lock(); send = v; mu.Unlock() }
	admit := func(c vnode.Caller, req vnode.Request) error {
		// B 的名单：只认 A。送字、量到 B 的往返按「字是谁的」（Origin）判，调用按调用方本人判。
		who := c.ID
		if c.Origin != "" {
			who = c.Origin
		}
		mu.Lock()
		ok := allowed && who == w.a.ID() && (send || req.Op != vnode.OpDeliver)
		mu.Unlock()
		if !ok {
			return errors.New("不在名单里")
		}
		return nil
	}
	w.bURL, w.bSrv = startNode(t, w.b, `{"delay_ms":10}`, w.bIn, admit)
	w.rURL, _ = startNode(t, w.r, `{"delay_ms":10}`, nil, nil)

	w.recvTokB = issueFor(t, w.b, stream.RightCall|stream.RightDeliver, w.a)
	recv, err := NewReceiver(ReceiverConfig{URL: w.bURL, Token: w.recvTokB, Identity: w.aPath})
	if err != nil {
		t.Fatal(err)
	}
	w.recv = recv
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	w.aTen, err = e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo", Config: json.RawMessage(`{"delay_ms":10}`)},
		"via-r": {Driver: "node", Config: cfg(t, map[string]any{"url": w.rURL, "token": issueFor(t, w.r, stream.RightCall, w.a), "profile": "echo", "identity": w.aPath})},
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{"url": w.bURL, "token": w.recvTokB, "profile": "echo", "identity": w.aPath})},
		"r":     {Route: &engine.RouteConfig{Candidates: []string{"local", "via-r", "via-b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func deliverTrip(t *testing.T, ten *engine.Tenant, profile, text string, recv ...contract.Receiver) (*engine.Session, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := ten.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Unary, Deliver: recv})
	if err != nil {
		return nil, "", err
	}
	sub := s.Subscribe(queue.Reliable, 64)
	s.Start()
	_ = s.Send(ctx, contract.Text(text))
	s.CloseInput()
	var got string
	for f := range sub.C() {
		if f.Kind == contract.KindText {
			got += string(f.Data)
		}
	}
	<-s.Done()
	return s, got, s.Err()
}

// 三种「由谁调」都把字送到 B，A 本机照样拿到字；B 知道字是 A 的、经谁送来。
func TestDeliverThreeWays(t *testing.T) {
	w := newDeliverWorld(t)
	cases := []struct {
		profile, node, via string
	}{
		{"local", "", ""},             // X = A：A 自己推给 B
		{"via-r", w.r.ID(), w.r.ID()}, // X = R：中继调，凭 A 的委托直接推给 B
		{"via-b", w.b.ID(), w.b.ID()}, // X = B：A 把声音交给 B，B 本机调，字不走网直接进 B 的收件
	}
	for _, c := range cases {
		s, got, err := deliverTrip(t, w.aTen, c.profile, "你好"+c.profile, w.recv)
		if err != nil || got != "你好"+c.profile {
			t.Fatalf("%s: got %q err %v", c.profile, got, err)
		}
		info := s.Info()
		if info.Node != c.node || len(info.Deliver) != 1 || info.Deliver[0] != w.b.ID() {
			t.Fatalf("%s: info %+v", c.profile, info)
		}
		d := w.bIn.wait(t)
		if d.err != nil || d.text != "你好"+c.profile || d.in.From != w.a.ID() || d.in.Via != c.via {
			t.Fatalf("%s: B got %+v", c.profile, d)
		}
		// 三种走法，B 送到没有都回报到 A 的会话（别的机器调时随结束报回来）。
		<-s.PushDone()
		if ds := s.Deliveries(); len(ds) != 1 || ds[w.b.ID()].State != contract.DeliveryDone {
			t.Fatalf("%s: deliveries %+v", c.profile, ds)
		}
	}
}

// B 把 A 移出名单：三种走法都送不进去；本机调和中继调时 A 自己的字照常（推字失败不拖垮会话），
// 交给 B 调时 B 不接这次调用（委托过不了名单）。
func TestDeliverDenied(t *testing.T) {
	w := newDeliverWorld(t)
	w.allowA(false)
	s, got, err := deliverTrip(t, w.aTen, "local", "hi", w.recv)
	if err != nil || got != "hi" {
		t.Fatalf("local: %q %v", got, err)
	}
	<-s.PushDone()
	if d := s.Deliveries()[w.b.ID()]; d.State != contract.DeliveryFailed || !strings.Contains(d.Error, vnode.ErrDenied.Error()) {
		t.Fatalf("local push %+v", d)
	}
	// 中继调：中继推给 B 被拒，原因回报到 A 的会话（以前只在中继那边）。
	s, got, err = deliverTrip(t, w.aTen, "via-r", "hi", w.recv)
	if err != nil || got != "hi" {
		t.Fatalf("via-r: %q %v", got, err)
	}
	if d := s.Deliveries()[w.b.ID()]; d.State != contract.DeliveryFailed || !strings.Contains(d.Error, vnode.ErrDenied.Error()) {
		t.Fatalf("via-r push %+v", d)
	}
	if _, _, err := deliverTrip(t, w.aTen, "via-b", "hi", w.recv); !errors.Is(err, vnode.ErrDenied) {
		t.Fatalf("via-b: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	w.bIn.mu.Lock()
	n := len(w.bIn.got)
	w.bIn.mu.Unlock()
	if n != 0 {
		t.Fatalf("B accepted %d deliveries while A was off the list", n)
	}
}

// 委托只能用在它绑定的那台、只能送字：R 拿着 A 给它的委托不能调 B 的模型；别的机器拿着也送不了；
// 没有来源证明送不了；A 的原凭证没送字权限时 NewReceiver 直接报错。
func TestDelegationLimits(t *testing.T) {
	w := newDeliverWorld(t)
	d, err := w.recv.Delegate(w.r.ID())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	dialB := func() stream.Conn {
		c, err := streamws.Dial(ctx, w.bURL)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if _, err := vnode.Open(ctx, dialB(), vnode.DialOptions{Identity: w.r, Token: d.Token}, vnode.Request{Op: vnode.OpCall, Profile: "echo", Mode: contract.Unary, Via: d.Via}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("call with delegation: %v", err)
	}
	c, err := vnode.Deliver(ctx, dialB(), vnode.DialOptions{Identity: w.r, Token: d.Token}, d.Via)
	if err != nil {
		t.Fatalf("deliver with delegation: %v", err)
	}
	if err := vnode.DeliverClose(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := w.bIn.wait(t); got.in.From != w.a.ID() || got.in.Via != w.r.ID() {
		t.Fatalf("inbound %+v", got.in)
	}
	if _, err := vnode.Deliver(ctx, dialB(), vnode.DialOptions{Identity: w.r, Token: d.Token}, nil); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("deliver without via: %v", err)
	}
	if _, err := vnode.Deliver(ctx, dialB(), vnode.DialOptions{Identity: w.b, Token: d.Token}, d.Via); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("delegation used by another machine: %v", err)
	}
	if _, err := NewReceiver(ReceiverConfig{URL: w.bURL, Token: issueFor(t, w.b, stream.RightCall, w.a), Identity: w.aPath}); err == nil {
		t.Fatal("receiver without deliver right accepted")
	}
}

// 按整段延迟选：量过之后，T(X) 最小的那条被选中；没量过时默认本机调。
func TestDeliverPicksByWholePath(t *testing.T) {
	w := newDeliverWorld(t)
	s, _, err := deliverTrip(t, w.aTen, "r", "x", w.recv)
	if err != nil {
		t.Fatal(err)
	}
	if s.Info().Node != "" {
		t.Fatalf("first call should be local (no data yet): %+v", s.Info())
	}
	w.bIn.wait(t)
	// 开会话时后台量了：A 到 B、A 到 R、R 到 B。等它量完。
	deadline := time.Now().Add(10 * time.Second)
	for {
		var ok bool
		for _, p := range w.aTen.Profiles() {
			if p.Name != "r" {
				continue
			}
			n := 0
			for _, c := range p.Route.Candidates {
				if c.Node != "" && c.RTTSamples > 0 {
					n++
				}
			}
			ok = n == 2
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background probe never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// echo 三台一样快，回环网络上各段都很短；哪条最小不确定，但一定有完整数据，会话信息里带估的整段。
	s, got, err := deliverTrip(t, w.aTen, "r", "y", w.recv)
	if err != nil || got != "y" {
		t.Fatalf("%q %v", got, err)
	}
	if s.Info().Legs == nil {
		t.Fatalf("legs missing: %+v", s.Info())
	}
	w.bIn.wait(t)
}
