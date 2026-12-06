package node

import (
	"context"
	"errors"
	"fmt"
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

// renewWorld：和 deliverWorld 一样的 A、R、B，但 B 的时钟偏差很小、A 交出去的委托很短，几秒就能看到过期和续期。
type renewWorld struct {
	a, r, b *stream.Identity
	bIn     *inbox
	allowA  func(bool)
	aTen    *engine.Tenant
	recv    contract.Receiver
}

const (
	renewSkew = 50 * time.Millisecond
	renewTTL  = 2 * time.Second // 凭证时间按秒记，太短了续一次可能还挪不动
)

func newRenewWorld(t *testing.T, recvTokTTL time.Duration) *renewWorld {
	t.Helper()
	dir := t.TempDir()
	w := &renewWorld{bIn: newInbox()}
	var aPath string
	w.a, aPath = ident(t, dir, "a")
	w.r, _ = ident(t, dir, "r")
	w.b, _ = ident(t, dir, "b")
	var mu sync.Mutex
	allowed := true
	w.allowA = func(v bool) { mu.Lock(); allowed = v; mu.Unlock() }
	admit := func(c vnode.Caller, req vnode.Request) error {
		who := c.ID
		if c.Origin != "" {
			who = c.Origin
		}
		mu.Lock()
		ok := who == w.a.ID() && (allowed || req.Op != vnode.OpDeliver)
		mu.Unlock()
		if !ok {
			return errors.New("不在名单里")
		}
		return nil
	}
	skew := func(s *nodegw.Server) { s.Skew = renewSkew }
	bURL, _ := startNodeWith(t, w.b, `{"delay_ms":1}`, w.bIn, admit, skew)
	rURL, _ := startNodeWith(t, w.r, `{"delay_ms":1}`, nil, nil, skew)

	tok, err := stream.Issue(w.b, stream.NodeAddr(w.b.PublicKey()), stream.Caveats{
		Rights: stream.RightCall | stream.RightDeliver, NotAfter: time.Now().Add(recvTokTTL), Holder: w.a.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.recv, err = NewReceiver(ReceiverConfig{URL: bURL, Token: tok.String(), Identity: aPath, DelegateTTL: renewTTL})
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	w.aTen, err = e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"via-r": {Driver: "node", Config: cfg(t, map[string]any{"url": rURL, "token": issueFor(t, w.r, stream.RightCall, w.a), "profile": "echo", "identity": aPath})},
		"via-b": {Driver: "node", Config: cfg(t, map[string]any{"url": bURL, "token": issueFor(t, w.b, stream.RightCall, w.a), "profile": "echo", "identity": aPath})},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// talk 开一个 Duplex 会话，每 every 说一句，一共 n 句（第 i 句是 "<i>;"），mid 在说到第 n/2 句时调用（可为 nil）。
// 返回 A 本机拿到的字。
func talk(t *testing.T, ten *engine.Tenant, profile string, recv contract.Receiver, n int, every time.Duration, mid func()) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := ten.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Deliver: []contract.Receiver{recv}})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 512, contract.KindText)
	s.Start()
	for i := range n {
		if i == n/2 && mid != nil {
			mid()
		}
		if err := s.Send(ctx, contract.Text(fmt.Sprintf("%d;", i))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(every)
	}
	s.CloseInput()
	var got strings.Builder
	for f := range sub.C() {
		got.WriteString(string(f.Data))
	}
	<-s.Done()
	if err := s.Err(); err != nil {
		t.Fatalf("%s: session error %v", profile, err)
	}
	return got.String()
}

func said(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%d;", i)
	}
	return b.String()
}

// collect 等 B 那边这次说话的每一路都结束，把各路的字按结束顺序拼起来；last 是最后一路的结束原因。
func (b *inbox) collect(t *testing.T, want string) (text string, paths int, errs []error) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for text != want {
		select {
		case d := <-b.done:
			text += d.text
			paths++
			errs = append(errs, d.err)
			if d.err != nil {
				return
			}
		case <-deadline:
			t.Fatalf("B 只收到 %q（%d 路）", text, paths)
		}
	}
	return
}

// 中继推字的会话比委托长：A 过了一半有效期就换发新委托，中继先用新委托连好 B、收掉旧连接再接着推，
// B 一个字不丢、顺序不乱，每一路都正常结束。不续的话 B 会在第一张委托到期时断开中继（见下一个测试）。
func TestDelegationRenewRelay(t *testing.T) {
	w := newRenewWorld(t, time.Hour)
	const n = 30
	got := talk(t, w.aTen, "via-r", w.recv, n, 150*time.Millisecond, nil) // 4.5 秒，委托 2 秒
	if got != said(n) {
		t.Fatalf("A got %q", got)
	}
	text, paths, errs := w.bIn.collect(t, said(n))
	if text != said(n) {
		t.Fatalf("B got %q errs %v", text, errs)
	}
	for _, e := range errs {
		if e != nil {
			t.Fatalf("a path ended with %v", e)
		}
	}
	if paths < 2 {
		t.Fatalf("relay never switched to a renewed delegation (%d paths)", paths)
	}
}

// 同上，但 B 在路由器后面、中继经常开节点牵线点对点连它：续期换连接时在已有的点对点链路上开新通道。
func TestDelegationRenewRelayViaRendezvous(t *testing.T) {
	w := newRVWorldWith(t, renewTTL, func(s *nodegw.Server) { s.Skew = renewSkew })
	const n = 30
	if got := talk(t, w.aTen, "via-r", w.recv, n, 150*time.Millisecond, nil); got != said(n) {
		t.Fatalf("A got %q", got)
	}
	text, paths, errs := w.bIn.collect(t, said(n))
	if text != said(n) || paths < 2 {
		t.Fatalf("B got %q in %d paths, errs %v", text, paths, errs)
	}
	for _, e := range errs {
		if e != nil {
			t.Fatalf("a path ended with %v", e)
		}
	}
}

// 收字方签给 A 的原凭证快到期时续不了（往下分的委托不会比原凭证长）：B 按到期断开中继这一路，
// A 自己的会话照常（推字失败不拖垮会话）。
func TestDelegationExpiresWithoutRenew(t *testing.T) {
	w := newRenewWorld(t, 1200*time.Millisecond)
	const n = 16
	got := talk(t, w.aTen, "via-r", w.recv, n, 150*time.Millisecond, nil)
	if got != said(n) {
		t.Fatalf("A got %q", got)
	}
	text, _, errs := w.bIn.collect(t, said(n))
	if last := errs[len(errs)-1]; !errors.Is(last, stream.ErrExpired) && !errors.Is(last, context.DeadlineExceeded) {
		t.Fatalf("B should cut the relay when the delegation expires: got %q, errs %v", text, errs)
	}
	if text == said(n) || !strings.HasPrefix(said(n), text) {
		t.Fatalf("B got %q", text)
	}
}

// A 把声音交给 B、B 本机调：字不走网，B 自己按委托到期和名单卡。续期把到期往后挪，4.5 秒的会话字一个不丢；
// 说到一半 B 关掉「可以给我送字」，后面的字就不收了，A 的会话照常。
func TestDelegationRenewLocal(t *testing.T) {
	w := newRenewWorld(t, time.Hour)
	const n = 30
	if got := talk(t, w.aTen, "via-b", w.recv, n, 150*time.Millisecond, nil); got != said(n) {
		t.Fatalf("A got %q", got)
	}
	text, paths, errs := w.bIn.collect(t, said(n))
	if text != said(n) || paths != 1 || errs[0] != nil {
		t.Fatalf("B got %q in %d paths, errs %v", text, paths, errs)
	}

	if got := talk(t, w.aTen, "via-b", w.recv, 6, 50*time.Millisecond, func() { w.allowA(false) }); got != said(6) {
		t.Fatalf("A got %q", got)
	}
	text, _, errs = w.bIn.collect(t, said(6))
	if !errors.Is(errs[len(errs)-1], vnode.ErrDenied) || text != said(3) {
		t.Fatalf("B should stop at the switch: got %q, errs %v", text, errs)
	}
}

// 中继限频、限连接数：一台调用方同时让中继去连的收字方有上限，新起的速度也有上限；超了回「太忙」，
// 发起方会换路。量往返也算（它同样要中继去连收字方）。
func TestRelayLimits(t *testing.T) {
	dir := t.TempDir()
	a, _ := ident(t, dir, "a")
	r, _ := ident(t, dir, "r")
	b1, _ := ident(t, dir, "b1")
	b2, _ := ident(t, dir, "b2")
	rURL, _ := startNodeWith(t, r, `{"delay_ms":1}`, nil, nil, func(s *nodegw.Server) {
		s.Limiter = nodegw.NewLimiter(nodegw.Limits{Outbound: 1, OutboundRate: 0.001, OutboundBurst: 2})
	})
	callTok := issueFor(t, r, stream.RightCall, a)
	deleg := func(b *stream.Identity) contract.Delegation {
		d, err := vnode.Delegate(a, issueFor(t, b, stream.RightDeliver, a), "ws://127.0.0.1:1/v1/node", r.ID(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	ctx := context.Background()
	open := func(ds ...contract.Delegation) (*vnode.ClientCall, error) {
		conn, err := streamws.Dial(ctx, rURL)
		if err != nil {
			t.Fatal(err)
		}
		return vnode.Open(ctx, conn, vnode.DialOptions{Identity: a, Token: callTok}, vnode.Request{Op: vnode.OpCall, Profile: "echo", Mode: contract.Duplex, Deliver: ds})
	}
	// 一次两个收字方：超过同时 1 个。
	if _, err := open(deleg(b1), deleg(b2)); !errors.Is(err, vnode.ErrBusy) {
		t.Fatalf("2 receivers with limit 1: %v", err)
	}
	// 一个可以；它开着时再来一个不行（同时 1 个）。
	c1, err := open(deleg(b1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open(deleg(b2)); !errors.Is(err, vnode.ErrBusy) {
		t.Fatalf("second concurrent: %v", err)
	}
	// 不带收字方的调用不受这几项限制。
	plain, err := open()
	if err != nil {
		t.Fatalf("plain call: %v", err)
	}
	plain.Close()
	c1.Close()
	// 关掉之后连接数还回来，但令牌桶（容量 2）已经用了 1 个：再一个可以，第三个太频繁。
	waitFree := func() *vnode.ClientCall {
		deadline := time.Now().Add(15 * time.Second)
		for {
			c, err := open(deleg(b1))
			if err == nil {
				return c
			}
			if !errors.Is(err, vnode.ErrBusy) || time.Now().After(deadline) {
				t.Fatalf("after close: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	c2 := waitFree()
	c2.Close()
	time.Sleep(engineGrace)
	if _, err := open(deleg(b1)); !errors.Is(err, vnode.ErrBusy) || !strings.Contains(err.Error(), "频繁") {
		t.Fatalf("rate limit: %v", err)
	}
	// 量往返带收字方同样扣令牌。
	conn, err := streamws.Dial(ctx, rURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := vnode.PingWith(ctx, conn, vnode.DialOptions{Identity: a, Token: callTok}, 1, vnode.Request{Deliver: []contract.Delegation{deleg(b1)}}); !errors.Is(err, vnode.ErrBusy) {
		t.Fatalf("ping with receivers: %v", err)
	}
}

// engineGrace：中继上的会话结束后，推字收尾、连接数归还要一点时间（收字方连不上时推字连接立刻失败）。
const engineGrace = 300 * time.Millisecond
