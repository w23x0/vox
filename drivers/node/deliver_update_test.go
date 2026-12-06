package node

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
)

// speech 是一次边说边出字的会话：say 送一句、等本机回声；states 记每个收字方出现过的情况。
type speech struct {
	t      *testing.T
	s      *engine.Session
	text   <-chan contract.Frame
	ctl    <-chan contract.Frame
	states map[string]contract.Delivery
}

func openTalk(t *testing.T, ten *engine.Tenant, profile string, recv ...contract.Receiver) *speech {
	t.Helper()
	s, err := ten.Open(context.Background(), engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Deliver: recv})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Cancel)
	tk := &speech{t: t, s: s, states: map[string]contract.Delivery{}}
	tk.text = s.Subscribe(queue.Reliable, 64, contract.KindText).C()
	tk.ctl = s.Subscribe(queue.Reliable, 256, contract.KindControl).C()
	s.Start()
	return tk
}

func (tk *speech) say(w string) {
	tk.t.Helper()
	_ = tk.s.Send(context.Background(), contract.Text(w))
	select {
	case f := <-tk.text:
		if string(f.Data) != w {
			tk.t.Fatalf("回声 %q，想要 %q", f.Data, w)
		}
	case <-time.After(10 * time.Second):
		tk.t.Fatalf("等 %q 的回声超时", w)
	}
}

// wait 等某个收字方出现过 want（各收字方情况交错到达，之前读到的也算）。
func (tk *speech) wait(node string, want contract.DeliveryState) contract.Delivery {
	tk.t.Helper()
	key := node + "/" + string(want)
	timeout := time.After(10 * time.Second)
	for {
		if d, ok := tk.states[key]; ok {
			delete(tk.states, key)
			return d
		}
		select {
		case f, ok := <-tk.ctl:
			if !ok {
				tk.t.Fatalf("等 %s 变成 %s 时会话结束了（%v）", shortID(node), want, tk.s.Err())
			}
			if d, ok := contract.ParseDelivery(f); ok {
				tk.states[d.Node+"/"+string(d.State)] = d
			}
		case <-timeout:
			tk.t.Fatalf("等 %s 变成 %s 超时；会话记的：%+v", shortID(node), want, tk.s.Deliveries())
		}
	}
}

func (tk *speech) end() {
	tk.t.Helper()
	tk.s.CloseInput()
	for range tk.text {
	}
	<-tk.s.Done()
	<-tk.s.PushDone()
	if err := tk.s.Err(); err != nil {
		tk.t.Fatal(err)
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// 说话中途加上、去掉 B：三种由谁调都立刻生效，B 只收到加上之后、去掉之前的那句；由谁调不变。
func TestDeliverUpdateMidCall(t *testing.T) {
	for _, c := range []struct{ profile, via string }{{"local", ""}, {"via-r", "r"}, {"via-b", "b"}} {
		t.Run(c.profile, func(t *testing.T) {
			w := newDeliverWorld(t)
			tk := openTalk(t, w.aTen, c.profile)
			node := tk.s.Info().Node
			tk.say("一")

			if err := tk.s.SetDeliver([]contract.Receiver{w.recv}); err != nil {
				t.Fatal(err)
			}
			tk.wait(w.b.ID(), contract.DeliverySending)
			tk.say("二")

			if err := tk.s.SetDeliver(nil); err != nil {
				t.Fatal(err)
			}
			d := w.bIn.wait(t)
			if d.err != nil || d.text != "二" || d.in.From != w.a.ID() {
				t.Fatalf("B 收到 %+v", d)
			}
			switch c.via {
			case "r":
				if d.in.Via != w.r.ID() {
					t.Fatalf("经 %s", d.in.Via)
				}
			case "b":
				if d.in.Via != w.b.ID() {
					t.Fatalf("经 %s", d.in.Via)
				}
			}
			tk.wait(w.b.ID(), contract.DeliveryDone)
			tk.say("三")
			tk.end()
			if tk.s.Info().Node != node {
				t.Fatalf("由谁调变了：%s → %s", node, tk.s.Info().Node)
			}
			if got := tk.s.Deliveries()[w.b.ID()]; got.State != contract.DeliveryDone {
				t.Fatalf("最后：%+v", got)
			}
			select {
			case extra := <-w.bIn.done:
				t.Fatalf("去掉之后 B 又收到 %+v", extra)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// 说话中途 B 关掉 A 的「可以给我送字」：三种由谁调都立刻报回 A「没送到」（带原因），A 自己的字照常。
func TestDeliverCutMidCall(t *testing.T) {
	for _, profile := range []string{"local", "via-r", "via-b"} {
		t.Run(profile, func(t *testing.T) {
			w := newDeliverWorld(t)
			tk := openTalk(t, w.aTen, profile, w.recv)
			tk.wait(w.b.ID(), contract.DeliverySending)
			tk.say("一")
			w.allowSend(false)
			if n := w.bSrv.Recheck(); n == 0 {
				t.Fatal("Recheck 没断开任何东西")
			}
			d := tk.wait(w.b.ID(), contract.DeliveryFailed)
			if !strings.Contains(d.Error, "不在名单里") {
				t.Fatalf("原因：%+v", d)
			}
			tk.say("二")
			tk.end()
			if got := tk.s.Deliveries()[w.b.ID()]; got.State != contract.DeliveryFailed {
				t.Fatalf("最后：%+v", got)
			}
			if bd := w.bIn.wait(t); bd.err == nil || strings.Contains(bd.text, "二") {
				t.Fatalf("B 那边：%+v", bd)
			}
		})
	}
}

// 中途加的收字方验不过（这里：B 不让 A 送字）：不断开调用，那一个报「没送到」回给 A。
func TestDeliverUpdateRefused(t *testing.T) {
	for _, profile := range []string{"local", "via-r", "via-b"} {
		t.Run(profile, func(t *testing.T) {
			w := newDeliverWorld(t)
			w.allowSend(false)
			tk := openTalk(t, w.aTen, profile)
			tk.say("一")
			if err := tk.s.SetDeliver([]contract.Receiver{w.recv}); err != nil {
				t.Fatal(err)
			}
			d := tk.wait(w.b.ID(), contract.DeliveryFailed)
			if !strings.Contains(d.Error, "不在名单里") && !strings.Contains(d.Error, vnode.ErrDenied.Error()) {
				t.Fatalf("原因：%+v", d)
			}
			tk.say("二")
			tk.end()
		})
	}
}

// 开始说话时没带收字方、说到一半才加上 B（中继推 / B 自己调）：中途加的委托同样短期，续期跟着换后的那组走，
// 比委托长的会话 B 也一个字不丢，每一路都正常结束。
func TestDeliverUpdateRenews(t *testing.T) {
	for _, profile := range []string{"via-r", "via-b"} {
		t.Run(profile, func(t *testing.T) {
			w := newRenewWorld(t, time.Hour)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, err := w.aTen.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex})
			if err != nil {
				t.Fatal(err)
			}
			sub := s.Subscribe(queue.Reliable, 512, contract.KindText)
			ctl := s.Subscribe(queue.Reliable, 256, contract.KindControl)
			s.Start()
			_ = s.Send(ctx, contract.Text("前;"))
			if f := <-sub.C(); string(f.Data) != "前;" {
				t.Fatalf("回声 %q", f.Data)
			}
			if err := s.SetDeliver([]contract.Receiver{w.recv}); err != nil {
				t.Fatal(err)
			}
			tk := &speech{t: t, s: s, ctl: ctl.C(), states: map[string]contract.Delivery{}}
			tk.wait(w.b.ID(), contract.DeliverySending)
			const n = 30
			for i := range n {
				_ = s.Send(ctx, contract.Text(fmt.Sprintf("%d;", i)))
				time.Sleep(150 * time.Millisecond) // 4.5 秒，委托 2 秒
			}
			s.CloseInput()
			for range sub.C() {
			}
			<-s.Done()
			if err := s.Err(); err != nil {
				t.Fatal(err)
			}
			text, paths, errs := w.bIn.collect(t, said(n))
			if text != said(n) {
				t.Fatalf("B got %q errs %v", text, errs)
			}
			if profile == "via-r" && paths < 2 {
				t.Fatalf("中继没换上续期的委托（%d 路）", paths)
			}
			for _, e := range errs {
				if e != nil {
					t.Fatalf("a path ended with %v", e)
				}
			}
			<-s.PushDone()
			if d := s.Deliveries()[w.b.ID()]; d.State != contract.DeliveryDone {
				t.Fatalf("最后：%+v", d)
			}
		})
	}
}
