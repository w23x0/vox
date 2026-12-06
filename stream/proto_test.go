package stream

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

// dial 用 Pipe 连上 h（同进程，但走完整协议）。
func dial(h *Host) Conn {
	a, b := Pipe()
	go h.Serve(context.Background(), b)
	return a
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等不到：%s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func text(s string) contract.Frame {
	return contract.Frame{Kind: contract.KindText, Codec: "text/plain", Data: []byte(s)}
}

// recvText 读一帧文本，超时失败。
func recvText(t *testing.T, s *Subscription) string {
	t.Helper()
	select {
	case f, ok := <-s.C():
		if !ok {
			t.Fatalf("订阅提前结束：%v", s.Err())
		}
		if f.Kind != contract.KindText {
			t.Fatalf("收到 %s 帧", f.Kind)
		}
		return string(f.Data)
	case <-time.After(5 * time.Second):
		t.Fatal("等帧超时")
	}
	return ""
}

func waitEnd(t *testing.T, s *Subscription) error {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-s.C():
			if !ok {
				return s.Err()
			}
		case <-timeout:
			t.Fatal("订阅没有结束")
		}
	}
}

func subCaveats(holder *Identity) Caveats {
	c := Caveats{Rights: RightSubscribe, NotAfter: time.Now().Add(time.Hour)}
	if holder != nil {
		c.Holder = holder.PublicKey()
	}
	return c
}

func TestLocalSealedWithIdentity(t *testing.T) {
	owner, bob := mustIdentity(t), mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, err := h.Publish(owner, PublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := p.Issue(subCaveats(bob))
	s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Welcome.Sealed {
		t.Fatal("应该是加密流")
	}
	eventually(t, "bob 成为成员", func() bool { return p.Members() == 1 })
	for i := range 3 {
		if err := p.Put(context.Background(), text(fmt.Sprint("你好", i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if got := recvText(t, s); got != fmt.Sprint("你好", i) {
			t.Fatalf("第 %d 帧 = %q", i, got)
		}
	}
	// 换密钥后照样能收。
	if err := p.Rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Put(context.Background(), text("新纪元"))
	if got := recvText(t, s); got != "新纪元" {
		t.Fatalf("换密钥后收到 %q", got)
	}
	if s.Dropped() != 0 {
		t.Fatalf("丢了 %d 帧", s.Dropped())
	}
	s.Close()
	eventually(t, "bob 离开", func() bool { return p.Members() == 0 })
}

func TestSharedKeyAndPlain(t *testing.T) {
	owner := mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()

	// 分享链接带密钥：订阅方不需要身份。
	p, _ := h.Publish(owner, PublishOptions{})
	k, _ := p.Key()
	tok, _ := p.Issue(subCaveats(nil))
	s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String(), Key: &k})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "订阅就位", func() bool { return p.st.out.Len() >= 2 })
	p.Put(context.Background(), text("带密钥"))
	if got := recvText(t, s); got != "带密钥" {
		t.Fatal(got)
	}
	s.Close()

	// 加密流，既没密钥也没身份：直接报错，不是连上了却什么都解不开。
	if _, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String()}); !errors.Is(err, ErrNoKey) {
		t.Fatalf("没密钥：%v", err)
	}

	// 不加密的流。
	pp, _ := h.Publish(owner, PublishOptions{Plain: true})
	ptok, _ := pp.Issue(subCaveats(nil))
	ps, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: ptok.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	eventually(t, "订阅就位", func() bool { return pp.st.out.Len() >= 2 })
	pp.Put(context.Background(), text("明文"))
	if got := recvText(t, ps); got != "明文" {
		t.Fatal(got)
	}
}

func TestRejections(t *testing.T) {
	owner, bob, eve := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, _ := h.Publish(owner, PublishOptions{Plain: true})
	sub := func(c Caveats, id *Identity) error {
		tok, err := p.Issue(c)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String(), Identity: id})
		if err == nil {
			s.Close()
		}
		return err
	}
	now := time.Now()
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"过期", sub(Caveats{Rights: RightSubscribe, NotAfter: now.Add(-time.Hour)}, nil), ErrExpired},
		{"未生效", sub(Caveats{Rights: RightSubscribe, NotBefore: now.Add(time.Hour), NotAfter: now.Add(2 * time.Hour)}, nil), ErrNotYetValid},
		{"只有发布权", sub(Caveats{Rights: RightPublish, NotAfter: now.Add(time.Hour)}, nil), ErrForbidden},
		{"缺持有者证明", sub(subCaveats(bob), nil), ErrHolderMissing},
		{"持有者不对", sub(subCaveats(bob), eve), ErrHolder},
		{"持有者正确", sub(subCaveats(bob), bob), nil},
	}
	for _, c := range cases {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s：得到 %v，想要 %v", c.name, c.err, c.want)
		}
		var re *RemoteError
		if c.want != nil && !errors.As(c.err, &re) {
			t.Errorf("%s：错误应来自服务端，得到 %T", c.name, c.err)
		}
	}

	// 请求凭证不允许的 Kind。
	tok, _ := p.Issue(Caveats{Rights: RightSubscribe, Kinds: []contract.Kind{contract.KindText}, NotAfter: now.Add(time.Hour)})
	if _, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String(), Kinds: []contract.Kind{contract.KindAudio}}); !errors.Is(err, ErrForbidden) {
		t.Errorf("越权 Kind：%v", err)
	}
	// 别的流的凭证。
	other, _ := NewAddr(owner.PublicKey())
	otok, _ := Issue(owner, other, subCaveats(nil))
	if _, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: otok.String()}); !errors.Is(err, ErrNoStream) {
		t.Errorf("没有的流：%v", err)
	}
	// 只有订阅权的凭证不能往流里发。
	stok, _ := p.Issue(subCaveats(nil))
	if _, err := NewUplink(context.Background(), dial(h), UplinkOptions{Token: stok.String()}); !errors.Is(err, ErrForbidden) {
		t.Errorf("订阅凭证去发布：%v", err)
	}
	// 普通内核不接受转发进来的流。
	stranger := mustIdentity(t)
	sp, _ := NewHost(HostOptions{}).Publish(stranger, PublishOptions{})
	if err := sp.Forward(context.Background(), dial(h), ForwardOptions{}); !errors.Is(err, ErrNoStream) {
		t.Errorf("非中继接受了转发：%v", err)
	}
}

func TestKindFilter(t *testing.T) {
	owner := mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, _ := h.Publish(owner, PublishOptions{Plain: true})
	tok, _ := p.Issue(Caveats{Rights: RightSubscribe, Kinds: []contract.Kind{contract.KindText}, NotAfter: time.Now().Add(time.Hour)})
	s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	eventually(t, "订阅就位", func() bool { return p.st.out.Len() >= 1 })
	p.Put(context.Background(), contract.Frame{Kind: contract.KindAudio, Codec: "opus", Data: []byte{1}})
	p.Put(context.Background(), contract.Control("secret", nil))
	p.Put(context.Background(), text("只要文本"))
	if got := recvText(t, s); got != "只要文本" {
		t.Fatal(got)
	}
}

func TestExpiryDisconnects(t *testing.T) {
	owner := mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, _ := h.Publish(owner, PublishOptions{Plain: true})
	tok, _ := p.Issue(Caveats{Rights: RightSubscribe, NotAfter: time.Now().Add(1500 * time.Millisecond)})
	s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: tok.String()})
	if err != nil {
		t.Fatal(err)
	}
	if err := waitEnd(t, s); !errors.Is(err, ErrExpired) {
		t.Fatalf("到期断开的原因：%v", err)
	}
}

func TestRevokeAndRotate(t *testing.T) {
	owner, bob, carol := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, _ := h.Publish(owner, PublishOptions{})

	// bob 拿到的是 carol 那张凭证往下削弱出来的？不：各发一张根凭证，bob 的再削弱一层。
	btok, _ := p.Issue(subCaveats(nil))
	bchild, err := btok.Attenuate(Caveats{Rights: RightSubscribe, Holder: bob.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	ctok, _ := p.Issue(subCaveats(carol))
	bs, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: bchild.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: ctok.String(), Identity: carol})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	eventually(t, "两人都成为成员", func() bool { return p.Members() == 2 })

	// 撤销上层（bob 的根凭证）：削弱出来的子凭证一起失效，连接被断开。
	p.RevokeToken(btok)
	if err := waitEnd(t, bs); !errors.Is(err, ErrRevoked) {
		t.Fatalf("bob 被断开的原因：%v", err)
	}
	if _, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: bchild.String(), Identity: bob}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("撤销后重连：%v", err)
	}
	if p.Members() != 1 {
		t.Fatalf("成员数 %d", p.Members())
	}
	if err := p.Rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Put(context.Background(), text("bob 看不到"))
	if got := recvText(t, cs); got != "bob 看不到" {
		t.Fatal(got)
	}
}

func TestUplinkIntoRoom(t *testing.T) {
	owner, bob := mustIdentity(t), mustIdentity(t)
	h := NewHost(HostOptions{})
	defer h.Close()
	p, _ := h.Publish(owner, PublishOptions{})
	k, _ := p.Key()
	stok, _ := p.Issue(subCaveats(nil))
	s, err := Subscribe(context.Background(), dial(h), SubscribeOptions{Token: stok.String(), Key: &k})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	eventually(t, "订阅就位", func() bool { return p.st.out.Len() >= 2 })

	ptok, _ := p.Issue(Caveats{Rights: RightPublish, Kinds: []contract.Kind{contract.KindText}, NotAfter: time.Now().Add(time.Hour)})
	// 加密流，发布方没密钥：拒绝。
	if _, err := NewUplink(context.Background(), dial(h), UplinkOptions{Token: ptok.String(), Identity: bob}); !errors.Is(err, ErrNoKey) {
		t.Fatalf("没密钥发布：%v", err)
	}
	u, err := NewUplink(context.Background(), dial(h), UplinkOptions{Token: ptok.String(), Identity: bob, Key: &k})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if err := u.Put(context.Background(), text("bob 说话")); err != nil {
		t.Fatal(err)
	}
	if got := recvText(t, s); got != "bob 说话" {
		t.Fatal(got)
	}
	// 发凭证不允许的 Kind：被服务端断开。
	u.Put(context.Background(), contract.Frame{Kind: contract.KindAudio, Codec: "opus", Data: []byte{1}})
	eventually(t, "越权发布被断开", func() bool { return errors.Is(u.Err(), ErrForbidden) })
}

func TestRelay(t *testing.T) {
	owner, bob, carol := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	home := NewHost(HostOptions{})
	defer home.Close()
	relay := NewHost(HostOptions{Relay: true})
	defer relay.Close()
	p, _ := home.Publish(owner, PublishOptions{})

	fwdErr := make(chan error, 1)
	go func() { fwdErr <- p.Forward(context.Background(), dial(relay), ForwardOptions{}) }()
	eventually(t, "中继上出现这个流", func() bool { return relay.lookup(p.Addr()) != nil })

	btok, _ := p.Issue(subCaveats(bob))
	ctok, _ := p.Issue(subCaveats(carol))
	bs, err := Subscribe(context.Background(), dial(relay), SubscribeOptions{Token: btok.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := Subscribe(context.Background(), dial(relay), SubscribeOptions{Token: ctok.String(), Identity: carol})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	// 两人经中继报到所有者，所有者重新验证后把密钥包给他们。
	eventually(t, "经中继成为成员", func() bool { return p.Members() == 2 })
	p.Put(context.Background(), text("经中继"))
	if got := recvText(t, bs); got != "经中继" {
		t.Fatal(got)
	}
	if got := recvText(t, cs); got != "经中继" {
		t.Fatal(got)
	}

	// 中继上看到的只有密文：有发布权的人往加密流里塞明文，中继也拒收。
	ptok, _ := p.Issue(Caveats{Rights: RightPublish, NotAfter: time.Now().Add(time.Hour)})
	u, err := NewUplink(context.Background(), dial(relay), UplinkOptions{Token: ptok.String()})
	if !errors.Is(err, ErrNoKey) {
		t.Fatalf("往加密流发明文：%v", err)
	}
	_ = u

	// 撤销：所有者把撤销名单推给中继，中继断开 bob、拒绝他重连；换密钥后 carol 照常收。
	p.RevokeToken(btok)
	if err := waitEnd(t, bs); !errors.Is(err, ErrRevoked) {
		t.Fatalf("bob 经中继被断开的原因：%v", err)
	}
	if _, err := Subscribe(context.Background(), dial(relay), SubscribeOptions{Token: btok.String(), Identity: bob}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("撤销后经中继重连：%v", err)
	}
	if err := p.Rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Put(context.Background(), text("换过密钥"))
	if got := recvText(t, cs); got != "换过密钥" {
		t.Fatal(got)
	}

	// 所有者关掉流：转发链路结束，中继上的流随之关闭，订阅方被告知。
	p.Close()
	if err := waitEnd(t, cs); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("流关闭后订阅方收到：%v", err)
	}
	<-fwdErr
	eventually(t, "中继清掉这个流", func() bool { return relay.Streams() == 0 })
}

// 中继自己不能冒充所有者往流里发密钥或撤销：它没有所有者私钥，身份证明过不了。
func TestRelayCannotForgeOwner(t *testing.T) {
	owner, mallory := mustIdentity(t), mustIdentity(t)
	relay := NewHost(HostOptions{Relay: true})
	defer relay.Close()
	home := NewHost(HostOptions{})
	p, _ := home.Publish(owner, PublishOptions{Plain: true})
	go p.Forward(context.Background(), dial(relay), ForwardOptions{})
	eventually(t, "中继上出现这个流", func() bool { return relay.lookup(p.Addr()) != nil })

	ptok, _ := p.Issue(Caveats{Rights: RightPublish, NotAfter: time.Now().Add(time.Hour)})
	u, err := NewUplink(context.Background(), dial(relay), UplinkOptions{Token: ptok.String(), Identity: mallory})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	u.Put(context.Background(), keyFrame(mallory.PublicKey(), []byte("假信封")))
	eventually(t, "冒发密钥被断开", func() bool { return errors.Is(u.Err(), ErrForbidden) })
}

// 替所有者往流里写的机器（调模型的中继）：只有它自己的上行能在它的流托管上建流；它先建流、先订阅，
// 所有者的转发链路后到时补报已在的订阅方，它和听的人都拿到密钥；所有者换密钥后它跟着换（OnKey → SetKey）。
func TestWriterAwaitsKey(t *testing.T) {
	owner, writer, bob, eve := mustIdentity(t), mustIdentity(t), mustIdentity(t), mustIdentity(t)
	home := NewHost(HostOptions{})
	defer home.Close()
	p, _ := home.Publish(owner, PublishOptions{})
	self := writer.PublicKey()
	relay := NewHost(HostOptions{AllowNew: func(_ Addr, pub []byte) bool { return string(pub) == string(self) }})
	defer relay.Close()

	wtok, _ := p.Issue(Caveats{Rights: RightPublish | RightSubscribe, NotAfter: time.Now().Add(time.Hour), Holder: writer.PublicKey()})
	etok, _ := p.Issue(Caveats{Rights: RightPublish, NotAfter: time.Now().Add(time.Hour), Holder: eve.PublicKey()})
	if _, err := NewUplink(context.Background(), dial(relay), UplinkOptions{Token: etok.String(), Identity: eve, AwaitKey: true}); !errors.Is(err, ErrNoStream) {
		t.Fatalf("别人在这里建流：%v", err)
	}
	u, err := NewUplink(context.Background(), dial(relay), UplinkOptions{Token: wtok.String(), Identity: writer, AwaitKey: true})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if err := u.Put(context.Background(), text("太早")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("没密钥就发：%v", err)
	}
	keys := make(chan Key, 4)
	ws, err := Subscribe(context.Background(), dial(relay), SubscribeOptions{Token: wtok.String(), Identity: writer,
		Kinds: []contract.Kind{contract.KindControl}, OnKey: func(k Key) { _ = u.SetKey(k); keys <- k }})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	btok, _ := p.Issue(subCaveats(bob))
	bs, err := Subscribe(context.Background(), dial(relay), SubscribeOptions{Token: btok.String(), Identity: bob})
	if err != nil {
		t.Fatal(err)
	}
	defer bs.Close()
	eventually(t, "两个订阅方都连上", func() bool { return len(relay.lookup(p.Addr()).conns) == 3 })

	go p.Forward(context.Background(), dial(relay), ForwardOptions{})
	eventually(t, "所有者补收到两个订阅方", func() bool { return p.Members() == 2 })
	<-keys
	if err := u.Put(context.Background(), text("中继写的")); err != nil {
		t.Fatal(err)
	}
	if got := recvText(t, bs); got != "中继写的" {
		t.Fatal(got)
	}
	if err := p.Rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if k := <-keys; k.Epoch != 2 {
		t.Fatalf("新纪元 %d", k.Epoch)
	}
	if err := u.Put(context.Background(), text("换过密钥")); err != nil {
		t.Fatal(err)
	}
	if got := recvText(t, bs); got != "换过密钥" {
		t.Fatal(got)
	}
}
