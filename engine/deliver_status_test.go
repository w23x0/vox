package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// memRecv 是测试用的收字方：字收在内存里；refuse 时连不上，cut 关闭时它先结束这一路（像被移出名单）。
type memRecv struct {
	id     string
	refuse error
	mu     sync.Mutex
	got    []string
	closed int
	cut    chan struct{}
}

func (r *memRecv) Node() string { return r.id }
func (r *memRecv) Open(context.Context) (contract.Pusher, error) {
	if r.refuse != nil {
		return nil, r.refuse
	}
	return &memPusher{r: r}, nil
}
func (r *memRecv) Ping(context.Context) (time.Duration, error) { return time.Millisecond, nil }
func (r *memRecv) Delegate(x string) (contract.Delegation, error) {
	return contract.Delegation{Node: r.id, Token: "to-" + x}, nil
}
func (r *memRecv) text() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

type memPusher struct{ r *memRecv }

var errCut = errors.New("被移出名单")

func (p *memPusher) Push(_ context.Context, f contract.Frame) error {
	if f.IsControl(contract.CtlDeliver) {
		panic("送字情况不该推给收字方")
	}
	if f.Kind == contract.KindText {
		p.r.mu.Lock()
		p.r.got = append(p.r.got, string(f.Data))
		p.r.mu.Unlock()
	}
	return nil
}
func (p *memPusher) Close() error {
	p.r.mu.Lock()
	p.r.closed++
	p.r.mu.Unlock()
	return nil
}
func (p *memPusher) Done() <-chan struct{} {
	if p.r.cut == nil {
		return nil
	}
	return p.r.cut
}
func (p *memPusher) Err() error { return errCut }

// seenDeliveries 记订阅里出现过的每个收字方的每种情况（各收字方的情况交错到达，按到达顺序等会漏）。
var seenMu sync.Mutex
var seen = map[<-chan contract.Frame]map[string]contract.Delivery{}

// waitDelivery 从订阅里等到某个收字方出现过 want（之前已读到的也算）。
func waitDelivery(t *testing.T, c <-chan contract.Frame, node string, want contract.DeliveryState) contract.Delivery {
	t.Helper()
	key := node + "/" + string(want)
	seenMu.Lock()
	m := seen[c]
	if m == nil {
		m = map[string]contract.Delivery{}
		seen[c] = m
	}
	seenMu.Unlock()
	timeout := time.After(3 * time.Second)
	for {
		seenMu.Lock()
		d, ok := m[key]
		if ok {
			delete(m, key)
		}
		seenMu.Unlock()
		if ok {
			return d
		}
		select {
		case f, ok := <-c:
			if !ok {
				t.Fatalf("等 %s 变成 %s 时订阅结束了", node, want)
			}
			if d, ok := contract.ParseDelivery(f); ok {
				seenMu.Lock()
				m[d.Node+"/"+string(d.State)] = d
				seenMu.Unlock()
			}
		case <-timeout:
			t.Fatalf("等 %s 变成 %s 超时", node, want)
		}
	}
}

// 本机调：每个收字方的情况都作为 CtlDeliver 发给订阅者——连接中、在送、没送到（带原因）；
// 送字情况不推给收字方，也不算首帧延迟。
func TestDeliverStatusLocal(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"a": hopProfile(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	ok := &memRecv{id: "B"}
	bad := &memRecv{id: "C", refuse: errors.New("连不上")}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "a", Mode: contract.Duplex, Deliver: []contract.Receiver{ok, bad}})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 64, contract.KindControl)
	s.Start()
	waitDelivery(t, sub.C(), "B", contract.DeliverySending)
	d := waitDelivery(t, sub.C(), "C", contract.DeliveryFailed)
	if d.Error != "连不上" {
		t.Fatalf("原因：%+v", d)
	}
	if _, ok := s.FirstText(); ok || s.firstOut.Load() != 0 {
		t.Fatal("送字情况不该算模型输出")
	}
	_ = s.Send(context.Background(), contract.Text("你好"))
	s.CloseInput()
	<-s.Done()
	<-s.PushDone()
	got := s.Deliveries()
	if got["B"].State != contract.DeliveryDone || got["C"].State != contract.DeliveryFailed {
		t.Fatalf("最后：%+v", got)
	}
	if txt := ok.text(); len(txt) != 1 || txt[0] != "你好" {
		t.Fatalf("B 收到 %v", txt)
	}
}

// 收字方先结束这一路（被移出名单）：没字可推的时候也立刻报没送到。
func TestDeliverStatusReceiverCuts(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"a": hopProfile(`{}`)}})
	b := &memRecv{id: "B", cut: make(chan struct{})}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "a", Mode: contract.Duplex, Deliver: []contract.Receiver{b}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel()
	sub := s.Subscribe(queue.Reliable, 64, contract.KindControl)
	s.Start()
	waitDelivery(t, sub.C(), "B", contract.DeliverySending)
	close(b.cut)
	if d := waitDelivery(t, sub.C(), "B", contract.DeliveryFailed); d.Error != errCut.Error() {
		t.Fatalf("原因：%+v", d)
	}
}

// 本机调时说话中途换收字方：新加的立刻开始收字，去掉的正常收尾、之后的字不再推给它；由谁调不变。
func TestSetDeliverLocal(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"a": hopProfile(`{}`)}})
	b, c := &memRecv{id: "B"}, &memRecv{id: "C"}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "a", Mode: contract.Duplex, Deliver: []contract.Receiver{b}})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 64, contract.KindControl)
	text := s.Subscribe(queue.Reliable, 64, contract.KindText)
	s.Start()
	waitDelivery(t, sub.C(), "B", contract.DeliverySending)
	say := func(w string) {
		t.Helper()
		_ = s.Send(context.Background(), contract.Text(w))
		if f := <-text.C(); string(f.Data) != w {
			t.Fatalf("回声 %q", f.Data)
		}
	}
	say("一")

	if err := s.SetDeliver([]contract.Receiver{b, c}); err != nil {
		t.Fatal(err)
	}
	waitDelivery(t, sub.C(), "C", contract.DeliverySending)
	say("二")

	if err := s.SetDeliver([]contract.Receiver{c}); err != nil {
		t.Fatal(err)
	}
	waitDelivery(t, sub.C(), "B", contract.DeliveryDone)
	say("三")
	s.CloseInput()
	<-s.Done()
	<-s.PushDone()

	if got := b.text(); len(got) != 2 || got[0] != "一" || got[1] != "二" {
		t.Fatalf("B 收到 %v", got)
	}
	if got := c.text(); len(got) != 2 || got[0] != "二" || got[1] != "三" {
		t.Fatalf("C 收到 %v", got)
	}
	if s.Info().Node != "" {
		t.Fatalf("由谁调变了：%+v", s.Info())
	}
	if err := s.SetDeliver(nil); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("结束后换：%v", err)
	}
}

// 别的机器调时说话中途换收字方：把整组新委托（绑定调模型的那台）交给它；它报回来的情况记进本机会话、发给订阅者。
func TestSetDeliverRemote(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"r": hopProfile(`{"node":"R"}`)}})
	b, c := &memRecv{id: "B"}, &memRecv{id: "C"}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "r", Mode: contract.Duplex, Deliver: []contract.Receiver{b}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel()
	sub := s.Subscribe(queue.Reliable, 64, contract.KindControl)
	s.Start()
	waitDelivery(t, sub.C(), "B", contract.DeliveryConnecting)
	if err := s.SetDeliver([]contract.Receiver{c}); err != nil {
		t.Fatal(err)
	}
	ds, _ := hopUpdate.Load().([]contract.Delegation)
	if len(ds) != 1 || ds[0].Node != "C" || ds[0].Token != "to-R" {
		t.Fatalf("交给 R 的委托：%+v", ds)
	}
	waitDelivery(t, sub.C(), "C", contract.DeliveryConnecting)
	// 远端报回来的情况（hop 原样回声输入，等于远端在输出里夹了一个 CtlDeliver）。
	_ = s.Send(context.Background(), contract.DeliveryFrame(contract.Delivery{Node: "C", State: contract.DeliveryFailed, Error: "B 拒收"}))
	if d := waitDelivery(t, sub.C(), "C", contract.DeliveryFailed); d.Error != "B 拒收" {
		t.Fatalf("%+v", d)
	}
	if got := s.Deliveries()["C"]; got.State != contract.DeliveryFailed {
		t.Fatalf("会话记的：%+v", got)
	}
	if s.firstOut.Load() != 0 {
		t.Fatal("远端报的送字情况不该算首帧")
	}
}
