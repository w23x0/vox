package node

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// 中继上的流跨调用常驻：A 留着所有者链路，两次调用之间听的人一直连着；A 换中继时旧那台的流关掉、
// 听的人去新那台；A 那边留够时间断开、或中继那边闲太久清掉流，听的人都会被断开，下次调用照常。

type subEvent struct {
	relay string
	err   error
}

type persistWorld struct {
	t      *testing.T
	ctx    context.Context
	ten    *engine.Tenant
	pub    *stream.Publication
	sealed bool
	events chan subEvent
	out    chan contract.Frame
}

func newPersistWorld(t *testing.T, sealed bool, relays ...*relayNode) *persistWorld {
	t.Helper()
	dir := t.TempDir()
	a, aPath := ident(t, dir, "a")
	b, _ := ident(t, dir, "b")
	profiles := map[string]engine.Profile{}
	for i, r := range relays {
		profiles[[]string{"r1", "r2"}[i]] = engine.Profile{Driver: "node", Config: cfg(t, map[string]any{"url": r.url, "token": r.callTok(t, a).String(), "profile": "echo", "identity": aPath})}
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	host := stream.NewHost(stream.HostOptions{})
	t.Cleanup(host.Close)
	pub, err := host.Publish(a, stream.PublishOptions{Plain: !sealed})
	if err != nil {
		t.Fatal(err)
	}
	subTok, err := pub.Issue(stream.Caveats{Rights: stream.RightSubscribe, NotAfter: time.Now().Add(time.Hour), Holder: b.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	var lr []vnode.ListenRelay
	for _, r := range relays {
		pt, err := r.callTok(t, a).Attenuate(stream.Caveats{Rights: stream.RightProbe, Holder: b.PublicKey()})
		if err != nil {
			t.Fatal(err)
		}
		lr = append(lr, vnode.ListenRelay{URL: r.url, Probe: pt.String()})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	w := &persistWorld{t: t, ctx: ctx, ten: ten, pub: pub, sealed: sealed, events: make(chan subEvent, 32), out: make(chan contract.Frame, 256)}
	go func() {
		_ = vnode.Listen(ctx, vnode.ListenOptions{
			Identity: b, Token: subTok.String(), Relays: lr, ProbeEvery: time.Hour,
			OnSubscribe: func(relay string, err error) { w.events <- subEvent{relay, err} },
		}, w.out)
	}()
	return w
}

// call 经 profile 开一次带代送的会话，等 B 在 wantRelay 上（已经连着就不用等）收到 text，然后结束会话。
func (w *persistWorld) call(profile string, d *contract.Delivery, text, wantRelay string, expectSubscribe bool) {
	t := w.t
	t.Helper()
	s, err := w.ten.Open(w.ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Deliver: d})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	if expectSubscribe {
		w.waitEvent(func(e subEvent) bool { return e.err == nil && e.relay == wantRelay }, "B subscribed at "+wantRelay)
	}
	if w.sealed {
		for w.pub.Members() < 2 { // 中继自己和 B 都拿到了密钥
			if w.ctx.Err() != nil {
				t.Fatalf("members = %d", w.pub.Members())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := s.Send(w.ctx, contract.Text(text)); err != nil {
		t.Fatal(err)
	}
	for got := ""; got != text; {
		select {
		case f := <-w.out:
			if f.Kind == contract.KindText {
				got = string(f.Data)
			}
		case e := <-w.events:
			t.Fatalf("B's subscription changed while waiting for %q: %+v", text, e)
		case <-w.ctx.Done():
			t.Fatalf("B never got %q", text)
		}
	}
	s.CloseInput()
	<-s.Done()
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
}

func (w *persistWorld) waitEvent(ok func(subEvent) bool, what string) {
	w.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e := <-w.events:
			if ok(e) {
				return
			}
		case <-timeout:
			w.t.Fatalf("timeout: %s", what)
		}
	}
}

// quiet 确认 d 这段时间里 B 的订阅没有变化（没断开、没换台）。
func (w *persistWorld) quiet(d time.Duration) {
	w.t.Helper()
	select {
	case e := <-w.events:
		w.t.Fatalf("B's subscription changed between calls: %+v", e)
	case <-time.After(d):
	}
}

func (w *persistWorld) links(want ...string) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := vnode.OwnerLinks(w.pub)
		slices.Sort(got)
		slices.Sort(want)
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("owner links %v, want %v", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func eachSealing(t *testing.T, f func(t *testing.T, sealed bool)) {
	for _, sealed := range []bool{true, false} {
		t.Run(map[bool]string{true: "sealed", false: "plain"}[sealed], func(t *testing.T) { f(t, sealed) })
	}
}

// 两次调用之间 B 一直连在同一台上，第二次的字从同一个订阅里来；A 留够时间后断开链路，B 被断开。
func TestDeliverStreamPersists(t *testing.T) {
	eachSealing(t, func(t *testing.T, sealed bool) {
		r := newRelay(t, "r1", `{}`, true)
		w := newPersistWorld(t, sealed, r)
		linger := 1500 * time.Millisecond
		w.call("r1", vnode.DeliveryWith(w.pub, vnode.DeliveryOptions{Linger: linger}), "一", r.url, true)
		w.links(r.id.ID())
		w.quiet(500 * time.Millisecond)
		// 每次开会话新建 Delivery（App 和 HTTP 入口就是这样）也复用同一条链路。
		w.call("r1", vnode.DeliveryWith(w.pub, vnode.DeliveryOptions{Linger: linger}), "二", r.url, false)
		w.links(r.id.ID())
		// 没人再用：留够时间后断开，中继上的流跟着关，B 被断开。
		w.waitEvent(func(e subEvent) bool { return e.err != nil && e.relay == r.url }, "B cut after linger")
		w.links()
	})
}

// A 换了一台中继：旧那台闲着的链路断开、流关掉，B 去新那台收字。
func TestDeliverSwitchRelay(t *testing.T) {
	eachSealing(t, func(t *testing.T, sealed bool) {
		r1 := newRelay(t, "r1", `{}`, true)
		r2 := newRelay(t, "r2", `{}`, true)
		w := newPersistWorld(t, sealed, r1, r2)
		w.call("r1", vnode.Delivery(w.pub), "一", r1.url, true)
		w.links(r1.id.ID())
		w.call("r2", vnode.Delivery(w.pub), "二", r2.url, true)
		w.links(r2.id.ID())
	})
}

// 中继那边闲太久清掉流：A 的链路和 B 都被断开；下一次调用 A 重新连上，B 重新找到。
func TestDeliverRelayIdle(t *testing.T) {
	eachSealing(t, func(t *testing.T, sealed bool) {
		r := newRelay(t, "r1", `{}`, true)
		r.srv.DeliverIdle = 500 * time.Millisecond
		w := newPersistWorld(t, sealed, r)
		w.call("r1", vnode.Delivery(w.pub), "一", r.url, true)
		w.waitEvent(func(e subEvent) bool { return e.err != nil && e.relay == r.url }, "B cut after relay idle")
		w.links()
		if n := r.srv.Streams.Streams(); n != 0 {
			t.Fatalf("relay still hosts %d streams", n)
		}
		w.call("r1", vnode.Delivery(w.pub), "二", r.url, true)
		w.links(r.id.ID())
	})
}
