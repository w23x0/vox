package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 只使用 run 的 JSON 行协议、临时生成的身份和回环服务。测试端只从视图取得公钥 ID。
type room struct {
	server    *stream.Identity
	url       string
	rev       *stream.Revocations
	uploads   atomic.Int32
	downloads atomic.Int32
}

func newRoom(t *testing.T) *room {
	t.Helper()
	return newRoomWithCheck(t, nil)
}

func newRoomWithCheck(t *testing.T, check func(node.Caller, node.Request) error) *room {
	t.Helper()
	sid, err := stream.NewIdentity()
	must(t, err)
	r := &room{server: sid, rev: stream.NewRevocations()}
	n := &nodegw.Server{Identity: sid, Revoked: r.rev.Revoked}
	if check == nil {
		check = n.Check
	}
	g := &flowgw.Server{Relay: true, Check: check}
	n.Session = g.ServeSession
	n.Flow = func(ctx context.Context, sc *node.ServerConn) error {
		c := sc.Caller()
		if c.Grant.AllowsScope("origin/" + c.ID) {
			r.uploads.Add(1)
		} else {
			r.downloads.Add(1)
		}
		return g.ServeFlow(ctx, sc)
	}
	server := httptest.NewServer(nodegw.Handler(n))
	t.Cleanup(server.Close)
	r.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type client struct {
	t       *testing.T
	room    *room
	id, dir string
	in      *json.Encoder
	out     chan plugin.Message
}

func (r *room) start(t *testing.T) *client {
	t.Helper()
	stdin, input := io.Pipe()
	output, stdout := io.Pipe()
	c := &client{t: t, room: r, dir: t.TempDir(), in: json.NewEncoder(input), out: make(chan plugin.Message, 64)}
	done := make(chan error, 1)
	go func() {
		done <- run(stdin, stdout)
		stdout.Close()
	}()
	go func() {
		defer close(c.out)
		d := json.NewDecoder(output)
		for {
			var m plugin.Message
			if d.Decode(&m) != nil {
				return
			}
			select {
			case c.out <- m:
			case <-t.Context().Done():
				return
			}
		}
	}()
	t.Cleanup(func() {
		input.Close()
		output.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("插件未退出")
		}
	})
	c.send(plugin.Message{Op: "start", Settings: map[string]string{
		"url": r.url, "identity": filepath.Join(c.dir, "device"), "session": filepath.Join(c.dir, "room.session"),
		"flows": c.dir, "rate": "16000",
	}})
	c.next("ready")
	c.id = c.panel().Identity
	return c
}

func (c *client) send(m plugin.Message) {
	c.t.Helper()
	must(c.t, c.in.Encode(m))
}

func (c *client) event(v any) {
	c.t.Helper()
	raw, err := json.Marshal(v)
	must(c.t, err)
	c.send(plugin.Message{Op: "event", ID: "connection", Value: raw})
}

func (c *client) offerText(sub plugin.Message) {
	c.t.Helper()
	if sub.Negotiation == "" {
		c.t.Fatal("缺少协商标识")
	}
	raw, err := json.Marshal(plugin.Candidates{Input: sub.Negotiation, Info: routing.Info{Kind: routing.Text}})
	must(c.t, err)
	c.send(plugin.Message{Op: "candidates", ID: sub.ID, Revision: 7, Value: raw})
}

func (c *client) approveText(sub plugin.Message) {
	c.t.Helper()
	c.offerText(sub)
	got := c.next("activate")
	if got.ID != sub.ID || got.Revision != 7 || got.Choice != sub.Negotiation {
		c.t.Fatal("未按本次授权激活", got)
	}
}

func (c *client) deliver(id string, stream uint64, value string) {
	c.t.Helper()
	raw, err := json.Marshal(value)
	must(c.t, err)
	c.send(plugin.Message{Op: "deliver", ID: id, Stream: stream, Value: raw})
}

func (c *client) next(op string) plugin.Message {
	c.t.Helper()
	wait := time.After(4 * time.Second)
	for {
		select {
		case m, ok := <-c.out:
			if !ok {
				c.t.Fatal("插件提前退出")
			}
			if m.Op == op {
				return m
			}
			if m.Op != "view" {
				c.t.Fatalf("等待 %s，收到 %s", op, m.Op)
			}
		case <-wait:
			c.t.Fatalf("等待 %s 超时", op)
		}
	}
}

func (c *client) panel() panelState {
	c.t.Helper()
	var p panelState
	must(c.t, json.Unmarshal(c.next("view").Value, &p))
	return p
}

func (c *client) flow(file string, p flowgw.Permit) *stream.Token {
	c.t.Helper()
	tok, err := p.Issue(c.room.server, c.id, time.Now().Add(time.Hour))
	must(c.t, err)
	must(c.t, os.WriteFile(filepath.Join(c.dir, file+".flow"), []byte(tok.String()), 0600))
	return tok
}

func (c *client) begin(action string, peers ...string) {
	c.t.Helper()
	m, err := (flowgw.Membership{Session: "meeting", Peers: peers}).Issue(c.room.server, c.id, time.Now().Add(time.Hour))
	must(c.t, err)
	must(c.t, os.WriteFile(filepath.Join(c.dir, "room.session"), []byte(m.String()), 0600))
	c.event(action)
}

func (c *client) connect(peers ...string) panelState {
	c.t.Helper()
	c.begin("connect", peers...)
	for {
		p := c.panel()
		if p.Phase == "connected" {
			return p
		}
		if p.Phase != "connecting" {
			c.t.Fatalf("连接异常 %s", p.Message)
		}
	}
}

func TestLocalReceiverKeepsExistingUpload(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "same")
	a.flow("send", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id, c.id}})
	for _, u := range []*client{b, c} {
		u.flow("recv", flowgw.Permit{Topic: topic, Channel: "down"})
	}
	a.connect(b.id, c.id)
	b.connect(a.id)
	old := a.next("subscribe")
	raw, err := json.Marshal(plugin.Candidates{Input: "picture", Info: routing.Info{Kind: routing.Image}, Options: []plugin.Option{{ID: "read"}}})
	must(t, err)
	a.send(plugin.Message{Op: "candidates", ID: old.ID, Revision: 7, Value: raw})
	a.next("activate")
	b.next("open")
	a.deliver(old.ID, 1, "before")
	b.next("data")

	// C 已有同源文字，无需接入 A 给 B 的处理或收到任何正文。
	c.begin("connectWithLocal", a.id)
	local := c.next("subscribe")
	if !local.LocalOnly || local.Source != a.id || local.Track != topic.Source.Track || local.Session != topic.Source.Session {
		t.Fatal("未限定本机候选的来源", local)
	}
	c.offerText(local)
	pending := a.next("subscribe")
	a.send(plugin.Message{Op: "candidates", ID: pending.ID, Revision: 8, Value: raw})
	if got := c.next("activate"); got.ID != local.ID || got.Choice != local.Negotiation {
		t.Fatal("未使用 C 的已有结果", got)
	}
	if got := a.next("unsubscribe"); got.ID != pending.ID {
		t.Fatal("不应为 C 更换或重启 A 的处理", got)
	}
	if row := a.panel().Transfers[0]; row.ID != old.ID || !slices.Equal(row.Ready, []string{b.id}) {
		t.Fatal("原有订阅或接收名单改变", row)
	}
	a.deliver(old.ID, 1, "after")
	if string(b.next("data").Value) != `"after"` || r.uploads.Load() != 1 {
		t.Fatal("原有上行受到了影响")
	}
	c.send(plugin.Message{Op: "end", ID: local.ID})
	if c.next("unsubscribe").ID != local.ID {
		t.Fatal("未释放本机处理")
	}
}

func textTopic(a *client, track string) flowgw.Topic {
	return flowgw.Topic{Source: routing.Source{Origin: a.id, Session: "meeting", Track: track}, Info: routing.Info{Kind: routing.Text}}
}

func TestLinkEquivalentChannels(t *testing.T) {
	for _, files := range [][]string{{"first", "last"}, {"last", "first"}} {
		t.Run("revoked-"+files[0], func(t *testing.T) {
			r := newRoom(t)
			a, b := r.start(t), r.start(t)
			topic := textTopic(a, "text")
			bad := a.flow(files[0], flowgw.Permit{Topic: topic, Channel: "a", Audience: []string{b.id}})
			r.rev.Revoke(bad.IDs()[0], bad.NotAfter())
			a.flow(files[1], flowgw.Permit{Topic: topic, Channel: "b", Audience: []string{b.id}})
			b.flow(files[0], flowgw.Permit{Topic: topic, Channel: "z"})
			b.flow(files[1], flowgw.Permit{Topic: topic, Channel: "a"})
			rev := b.flow("third", flowgw.Permit{Topic: topic, Channel: "closed"})
			r.rev.Revoke(rev.IDs()[0], rev.NotAfter())
			if len(a.connect(b.id).Transfers) != 1 || len(b.connect(a.id).Transfers) != 1 {
				t.Fatal("同一需求有多个端口")
			}
			sub := a.next("subscribe")
			if r.uploads.Load() != 0 {
				t.Fatal("绑定前就打开了上行")
			}
			a.approveText(sub)
			open := b.next("open")
			sender, receiver := a.panel().Transfers[0], b.panel().Transfers[0]
			if sender.ID != sub.ID || receiver.ID != open.ID || sender.Channel != "b" || receiver.Channel != "a" || sub.Target != b.id {
				t.Fatal("选择受文件名影响或目标不符")
			}
			if r.uploads.Load() != 0 || r.downloads.Load() != 2 {
				t.Fatal("静默时打开了上行，或没有登记所有可用下行")
			}
			b.event("retry")
			if p := b.panel(); p.Message != "" || len(p.Transfers) != 1 || p.Transfers[0].ID != open.ID {
				t.Fatal("重试导致重复订阅")
			}
			a.deliver(sub.ID, 1, "first")
			m := b.next("data")
			if m.ID != open.ID || m.Stream != open.Stream || string(m.Value) != `"first"` || r.uploads.Load() != 1 || r.downloads.Load() != 2 {
				t.Fatal("未使用确认过的连接")
			}
			b.event(map[string]string{"stop": open.ID})
			if b.next("close").ID != open.ID || a.next("unsubscribe").ID != sub.ID {
				t.Fatal("单独结束接收未解除绑定")
			}
		})
	}
}

func TestLinkRejectsAmbiguousDemandOnly(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "source")
	a.flow("narrow", flowgw.Permit{Topic: topic, Channel: "up-a", Audience: []string{b.id}})
	a.flow("wide", flowgw.Permit{Topic: topic, Channel: "up-b", Audience: []string{b.id, c.id}})
	down := flowgw.Permit{Topic: topic, Channel: "down"}
	b.flow("recv", down)
	c.flow("recv", down)
	a.connect(b.id, c.id)
	b.connect(a.id)
	p := a.panel()
	if !strings.Contains(p.Message, "已拒绝") {
		t.Fatal("没有明确拒绝受众不同的歧义")
	}
	for _, row := range p.Transfers {
		if len(row.Failures) != 1 || row.Failures[0].Receiver != b.id {
			t.Fatal("冲突的授权没有标明被拒绝的成员", row)
		}
	}
	if p := b.panel(); p.Transfers[0].Active || p.Message == "" {
		t.Fatal("歧义时接收未结束")
	}
	c.connect(a.id)
	sub := a.next("subscribe")
	if sub.Target != c.id {
		t.Fatal("订阅包含未就绪或已拒绝的成员")
	}
	a.approveText(sub)
	c.next("open")
	a.deliver(sub.ID, 2, "ok")
	if string(c.next("data").Value) != `"ok"` {
		t.Fatal("无歧义的需求受影响")
	}
}

func TestLinkRetryKeepsOtherSourceFailure(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	// 两个来源同名同通道。a 尚未上线，c 不在本次会话的授权名单内。
	topic := textTopic(a, "same")
	a.flow("up", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id}})
	b.flow("first", flowgw.Permit{Topic: topic, Channel: "down"})
	b.flow("second", flowgw.Permit{Topic: textTopic(c, "same"), Channel: "down"})
	b.connect(a.id)
	failed := b.panel().Transfers
	if len(failed) != 2 || failed[0].Peer != a.id || failed[1].Peer != c.id ||
		len(failed[0].Failures) != 1 || len(failed[1].Failures) != 1 ||
		!strings.Contains(failed[0].Failures[0].Reason, "断开") || !strings.Contains(failed[1].Failures[0].Reason, "授权") {
		t.Fatal("未按来源保留各自的失败", failed)
	}

	a.connect(b.id)
	b.event("retry")
	pending := b.panel()
	for i, row := range pending.Transfers {
		if !slices.Equal(row.Failures, failed[i].Failures) {
			t.Fatal("仅发起重试就改掉了原来的失败", row)
		}
	}
	a.approveText(a.next("subscribe"))
	open := b.next("open")
	p := b.panel()
	if p.Transfers[0].ID != open.ID || len(p.Transfers[0].Failures) != 0 ||
		!slices.Equal(p.Transfers[1].Failures, failed[1].Failures) || p.Message != failed[1].Failures[0].Reason {
		t.Fatal("重试成功后应只留下另一来源的问题", p)
	}
	b.event("disconnect")
	b.next("close")
	if idle := b.panel(); idle.Phase != "idle" || len(idle.Transfers) != 0 || idle.Message == p.Message {
		t.Fatal("断开后仍保留失败", idle)
	}
	a.next("unsubscribe")
	fresh := b.connect(a.id, c.id)
	if fresh.Message != "" || len(fresh.Transfers[1].Failures) != 0 {
		t.Fatal("新连接沿用了旧连接的失败", fresh)
	}
}

func TestLinkSharedFailureClearsOnlyForRecoveredMember(t *testing.T) {
	var busy atomic.Bool
	r := newRoomWithCheck(t, func(node.Caller, node.Request) error {
		if busy.Load() {
			return node.ErrLimit
		}
		return nil
	})
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "shared")
	a.flow("send", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id, c.id}})
	for _, receiver := range []*client{b, c} {
		receiver.flow("recv", flowgw.Permit{Topic: topic, Channel: "down"})
	}
	a.connect(b.id, c.id)
	busy.Store(true)
	b.connect(a.id)
	a.offerText(a.next("subscribe"))
	a.next("unsubscribe")
	failed := a.panel().Transfers[0].Failures
	down := b.panel().Transfers[0].Failures
	if len(failed) != 1 || failed[0].Receiver != b.id || failed[0].Reason == "" ||
		len(down) != 1 || down[0].Reason != failed[0].Reason {
		t.Fatal("未在收发两端标出失败的需求", failed, down)
	}

	c.connect(a.id)
	a.offerText(a.next("subscribe"))
	a.next("unsubscribe")
	both := a.panel().Transfers[0]
	if len(both.Failures) != 2 || both.Failures[0].Receiver != both.Audience[0] || both.Failures[1].Receiver != both.Audience[1] {
		t.Fatal("同一端点的两个成员应分别保留失败", both)
	}
	if len(c.panel().Transfers[0].Failures) != 1 {
		t.Fatal("第二个成员未收到失败提示")
	}
	busy.Store(false)
	c.event("retry")
	a.approveText(a.next("subscribe"))
	c.next("open")
	if row := a.panel().Transfers[0]; !slices.Equal(row.Ready, []string{c.id}) || !slices.Equal(row.Failures, failed) {
		t.Fatal("另一成员成功后丢失原失败", row)
	}
	a.event("retry")
	if p := a.panel(); p.Message == "" || !slices.Equal(p.Transfers[0].Failures, failed) {
		t.Fatal("重试接收抹掉了发送问题", p)
	}
	b.event("retry")
	if p := b.panel(); !slices.Equal(p.Transfers[0].Failures, down) {
		t.Fatal("尚未确认就清除了接收失败", p)
	}
	a.next("unsubscribe")
	a.approveText(a.next("subscribe"))
	b.next("open")
	sender, receiver := a.panel(), b.panel()
	if len(sender.Transfers[0].Ready) != 2 || !receiver.Transfers[0].Active ||
		len(sender.Transfers[0].Failures) != 0 || len(receiver.Transfers[0].Failures) != 0 ||
		sender.Message != "" || receiver.Message != "" {
		t.Fatal("同一成员恢复后仍显示失败", sender, receiver)
	}
}

func TestLinkEndReasonUsesOnlyVerifiedNoRouteText(t *testing.T) {
	e := flowgw.Event{Kind: flowgw.Ended, Reason: "no_route", SelectionReason: "候选路径均被排除"}
	if got := endReason(e, false); got != e.SelectionReason {
		t.Fatal("未采用本机复算的失败理由", got)
	}
	e.SelectionReason = ""
	if got := endReason(e, false); got == "" || strings.Contains(got, "no_route") {
		t.Fatal("缺少安全兜底", got)
	}
	e.SelectionReason = "unexpected-text"
	for _, code := range []string{"denied", "offline", "untrusted-token"} {
		e.Reason = code
		if got := endReason(e, false); got == "" || strings.Contains(got, code) || strings.Contains(got, e.SelectionReason) {
			t.Fatal("错误展示了未经核实的原因", got)
		}
	}
}

func TestLinkNewReceiverRequiresBindingAndCanStopIndependently(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "shared")
	a.flow("send", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id, c.id}})
	down := flowgw.Permit{Topic: topic, Channel: "down"}
	b.flow("recv", down)
	c.flow("recv", down)
	a.connect(b.id, c.id)
	b.connect(a.id)
	old := a.next("subscribe")
	a.approveText(old)
	state := a.panel().Transfers[0]
	if old.Target != b.id || len(state.Audience) != 2 || !slices.Equal(state.Ready, []string{b.id}) {
		t.Fatal("凭证受众与实际 Ready 名单混淆")
	}
	b.next("open")
	a.deliver(old.ID, 11, "before")
	b.next("data")
	c.connect(a.id)
	if a.next("unsubscribe").ID != old.ID {
		t.Fatal("旧目标未撤销")
	}
	sub := a.next("subscribe")
	if sub.ID == old.ID || !strings.Contains(sub.Target, b.id) || !strings.Contains(sub.Target, c.id) {
		t.Fatal("新名单未请求重新绑定")
	}
	if row := a.panel().Transfers[0]; row.ID != sub.ID || !slices.Equal(row.Ready, []string{b.id}) {
		t.Fatal("等待确认的成员被计入 Ready")
	}
	a.deliver(old.ID, 11, "stale")
	a.send(plugin.Message{Op: "end", ID: old.ID, Stream: 11})
	a.deliver(sub.ID, 12, "unapproved")
	a.approveText(sub)
	a.deliver(sub.ID, 12, "approved")
	if string(b.next("data").Value) != `"approved"` {
		t.Fatal("发出了旧目标的数据")
	}
	c.next("open")
	if row := a.panel().Transfers[0]; len(row.Ready) != 2 {
		t.Fatal("未更新 Ready")
	}
	a.deliver(sub.ID, 12, "both")
	if string(b.next("data").Value) != `"both"` {
		t.Fatal("第一个成员意外退出")
	}
	if string(c.next("data").Value) != `"approved"` || string(c.next("data").Value) != `"both"` {
		t.Fatal("新成员收到旧内容")
	}
	a.event(map[string]string{"stop": sub.ID, "receiver": c.id})
	c.next("close")
	if row := a.panel().Transfers[0]; row.ID != sub.ID || !slices.Equal(row.Ready, []string{b.id}) || len(row.Audience) != 2 {
		t.Fatal("单人退出改变了其他成员或授权")
	}
	a.deliver(sub.ID, 12, "last")
	if string(b.next("data").Value) != `"last"` || r.uploads.Load() != 1 {
		t.Fatal("原有上行没有被复用")
	}
	a.event(map[string]string{"stop": sub.ID})
	a.next("unsubscribe")
	b.next("close")
}

func TestLinkTwoSourcesWithSameChannelNames(t *testing.T) {
	r := newRoom(t)
	a, b := r.start(t), r.start(t)
	for _, track := range []string{"first", "second"} {
		topic := textTopic(a, track)
		a.flow(track, flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id}})
		b.flow(track, flowgw.Permit{Topic: topic, Channel: "down"})
	}
	a.connect(b.id)
	b.connect(a.id)
	first, second := a.next("subscribe"), a.next("subscribe")
	a.approveText(first)
	a.approveText(second)
	sending := a.panel().Transfers
	b.next("open")
	b.next("open")
	receiving := b.panel().Transfers
	if len(sending) != 2 || len(receiving) != 2 || sending[0].ID == sending[1].ID || receiving[0].ID == receiving[1].ID {
		t.Fatal("两个来源没有独立的订阅")
	}
	for i, row := range sending {
		if row.Track != receiving[i].Track {
			t.Fatal("发送和接收来源不符")
		}
		a.deliver(row.ID, uint64(i+1), row.Track)
		got := b.next("data")
		if got.ID != receiving[i].ID || string(got.Value) != `"`+row.Track+`"` {
			t.Fatal("内容跨来源")
		}
	}
	a.event(map[string]string{"stop": sending[0].ID})
	if a.next("unsubscribe").ID != sending[0].ID || b.next("close").ID != receiving[0].ID {
		t.Fatal("撤销了错误的订阅")
	}
	a.deliver(sending[0].ID, 1, "stale")
	a.deliver(sending[1].ID, 2, "still live")
	if got := b.next("data"); got.ID != receiving[1].ID || string(got.Value) != `"still live"` {
		t.Fatal("其他实例受影响")
	}
}

func TestJoinKeepsApprovedChannelWhenAlternativeRecovers(t *testing.T) {
	var busy atomic.Pointer[stream.TokenID]
	r := newRoomWithCheck(t, func(c node.Caller, _ node.Request) error {
		if blocked := busy.Load(); blocked != nil && c.Grant.IDs[0] == *blocked {
			return node.ErrLimit
		}
		return nil
	})
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "shared")
	first := a.flow("first", flowgw.Permit{Topic: topic, Channel: "a", Audience: []string{b.id, c.id}})
	busy.Store(&first.IDs()[0])
	a.flow("second", flowgw.Permit{Topic: topic, Channel: "b", Audience: []string{b.id, c.id}})
	for _, receiver := range []*client{b, c} {
		receiver.flow("down", flowgw.Permit{Topic: topic, Channel: "down"})
	}
	a.connect(b.id, c.id)
	b.connect(a.id)
	sub := a.next("subscribe")
	a.approveText(sub)
	if a.panel().Transfers[0].Channel != "b" {
		t.Fatal("没有排除正在忙的通道")
	}
	b.next("open")
	a.deliver(sub.ID, 1, "first")
	b.next("data")
	busy.Store(nil)
	c.connect(a.id)
	a.next("unsubscribe")
	shared := a.next("subscribe")
	a.approveText(shared)
	if row := a.panel().Transfers[0]; row.Channel != "b" || len(row.Ready) != 2 {
		t.Fatal(row)
	}
	c.next("open")
	a.deliver(shared.ID, 1, "shared")
	for _, receiver := range []*client{b, c} {
		if string(receiver.next("data").Value) != `"shared"` {
			t.Fatal("共享内容不一致")
		}
	}
	if r.uploads.Load() != 1 {
		t.Fatal("重复打开上行")
	}
}

func TestLastReadyReceiverLeavesBeforeNewBinding(t *testing.T) {
	for _, started := range []bool{false, true} {
		name := "silent"
		if started {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			r := newRoom(t)
			a, b, c := r.start(t), r.start(t), r.start(t)
			topic := textTopic(a, "shared")
			a.flow("up", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id, c.id}})
			for _, receiver := range []*client{b, c} {
				receiver.flow("down", flowgw.Permit{Topic: topic, Channel: "down"})
			}
			a.connect(b.id, c.id)
			b.connect(a.id)
			first := a.next("subscribe")
			a.approveText(first)
			b.next("open")
			if started {
				a.deliver(first.ID, 1, "old")
				b.next("data")
			}
			c.connect(a.id)
			a.next("unsubscribe")
			old := a.next("subscribe")
			b.event("disconnect")
			if a.next("unsubscribe").ID != old.ID {
				t.Fatal("未撤回旧目标")
			}
			fresh := a.next("subscribe")
			if fresh.Target != c.id || fresh.Negotiation == old.Negotiation {
				t.Fatal("无人继续共享时仍沿用原目标或处理")
			}
			a.approveText(fresh)
			c.next("open")
			a.deliver(fresh.ID, 2, "new")
			if string(c.next("data").Value) != `"new"` {
				t.Fatal("新目标没能单独接收新来源")
			}
		})
	}
}

func TestPendingJoinCancelledKeepsOriginalProcessing(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	topic := textTopic(a, "shared")
	a.flow("up", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id, c.id}})
	for _, receiver := range []*client{b, c} {
		receiver.flow("down", flowgw.Permit{Topic: topic, Channel: "down"})
	}
	a.connect(b.id, c.id)
	b.connect(a.id)
	orig := a.next("subscribe")
	raw, err := json.Marshal(plugin.Candidates{Input: "camera", Info: routing.Info{Kind: routing.Image}, Options: []plugin.Option{{ID: "read"}}})
	must(t, err)
	a.send(plugin.Message{Op: "candidates", ID: orig.ID, Revision: 7, Value: raw})
	if a.next("activate").Choice != "read" {
		t.Fatal("未启用本机处理")
	}
	b.next("open")
	a.deliver(orig.ID, 1, "first")
	b.next("data")
	c.connect(a.id)
	pending := a.next("subscribe")
	a.deliver(orig.ID, 1, "waiting")
	c.event("disconnect")
	if a.next("unsubscribe").ID != pending.ID {
		t.Fatal("取消新增接收者时关闭了原处理")
	}
	a.send(plugin.Message{Op: "candidates", ID: pending.ID, Revision: 8, Value: raw})
	a.deliver(orig.ID, 1, "next")
	if string(b.next("data").Value) != `"next"` || r.uploads.Load() != 1 {
		t.Fatal("补发了旧内容或重复打开上行")
	}
	a.event(map[string]string{"stop": orig.ID})
	if a.next("unsubscribe").ID != orig.ID {
		t.Fatal("原处理未释放")
	}
}
