package main

import (
	"encoding/json"
	"testing"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
)

func TestLinkReceiveOnlyPendingSource(t *testing.T) {
	r := newRoom(t)
	a, b, c := r.start(t), r.start(t), r.start(t)
	for _, sender := range []*client{a, b} {
		topic := textTopic(sender, "same")
		sender.flow("send", flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{c.id}})
		c.flow(sender.id, flowgw.Permit{Topic: topic, Channel: "down"})
		sender.connect(c.id)
	}
	receive := func(id string) { c.event(map[string]string{"receive": id}) }
	rows := func() (flowState, flowState) {
		t.Helper()
		p := c.panel()
		if len(p.Transfers) != 2 || p.Message != "" {
			t.Fatal("接收项异常", p)
		}
		x, y := p.Transfers[0], p.Transfers[1]
		if x.Peer != a.id {
			x, y = y, x
		}
		if x.Peer != a.id || y.Peer != b.id {
			t.Fatal("来源不符", p)
		}
		return x, y
	}

	c.begin("connectWithLocal", a.id, b.id)
	local, old := c.next("subscribe"), c.next("subscribe")
	if local.Source != a.id {
		local, old = old, local
	}
	if !local.LocalOnly || !old.LocalOnly || local.Source != a.id || old.Source != b.id || r.downloads.Load() != 0 {
		t.Fatal("未选源就申请了下行或未按来源分别请求本机输入", local, old)
	}

	// 先让甲提交候选，等乙的停止回执到达后再让发布端回应，确保此时甲仍在协商。
	c.offerText(local)
	pub := a.next("subscribe")
	receive(local.ID)
	c.event(map[string]string{"stop": old.ID})
	if c.next("unsubscribe").ID != old.ID {
		t.Fatal("甲已提交候选，不能再切到普通接收")
	}

	// 甲已有同源文字，发布端还需读图。
	raw, err := json.Marshal(plugin.Candidates{Input: "picture", Info: routing.Info{Kind: routing.Image}, Options: []plugin.Option{{ID: "read"}}})
	must(t, err)
	a.send(plugin.Message{Op: "candidates", ID: pub.ID, Revision: 7, Value: raw})
	if got := c.next("activate"); got.ID != local.ID || got.Choice != local.Negotiation {
		t.Fatal("甲未使用已授权的本机输入", got)
	}

	// 乙重新待选后，旧端口、未知端口和甲已激活的端口都不能触发下行。
	c.event("retry")
	pending := c.next("subscribe")
	if !pending.LocalOnly || pending.Source != b.id || pending.ID == old.ID {
		t.Fatal("乙未重新请求本机输入", pending)
	}
	c.panel() // 读掉这次重试的快照，下一次重试用来核对以下操作的结果。
	receive(old.ID)
	receive("flow-999")
	receive(local.ID)
	c.event("retry")
	x, y := rows()
	if x.ID != local.ID || !x.Active || !x.LocalOnly || y.ID != pending.ID || y.Active || r.downloads.Load() != 1 {
		t.Fatal("无效操作改变了甲的授权或提前接收了乙", x, y)
	}

	receive(y.ID)
	if c.next("unsubscribe").ID != pending.ID {
		t.Fatal("未单独撤回乙的待选请求")
	}
	up := b.next("subscribe")
	// 旧请求的视图事件、候选和结束通知晚到，不能接管或中断新的下行。
	receive(pending.ID)
	c.offerText(pending)
	c.send(plugin.Message{Op: "end", ID: pending.ID})
	b.approveText(up)
	open := c.next("open")
	c.panel()
	receive(open.ID)
	c.event("retry")
	x, y = rows()
	if open.Source != b.id || open.ID == pending.ID || y.ID != open.ID || !y.Active || y.LocalOnly ||
		x.ID != local.ID || !x.Active || !x.LocalOnly {
		t.Fatal("应仅乙使用普通接收，甲保持原本机授权", open, x, y)
	}
	b.deliver(up.ID, 1, "from-b")
	if got := c.next("data"); got.ID != open.ID || got.Stream != open.Stream || string(got.Value) != `"from-b"` ||
		r.downloads.Load() != 2 || r.uploads.Load() != 1 {
		t.Fatal("乙的内容或实际收发连接数不符", got, r.downloads.Load(), r.uploads.Load())
	}
}
