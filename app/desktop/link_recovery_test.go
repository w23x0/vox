//go:build linux

package desktop

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestLinkRecoveryRequiresNewBinding(t *testing.T) {
	const link = "vox.link"
	pkg := linkPackage(t)
	sid, err := stream.NewIdentity()
	mustPlugin(t, err)
	node := &nodegw.Server{Identity: sid}
	relay := &flowgw.Server{Relay: true, Check: node.Check}
	node.Session, node.Flow = relay.ServeSession, relay.ServeFlow
	server := httptest.NewServer(nodegw.Handler(node))
	t.Cleanup(server.Close)
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	a, b, c := newLinkUser(t), newLinkUser(t), newLinkUser(t)
	peers := []string{b.id.ID(), c.id.ID()}
	topic := flowgw.Topic{Source: routing.Source{Session: "room", Origin: a.id.ID(), Track: "typed"}, Info: routing.Info{Kind: routing.Captions}}
	down := flowgw.Permit{Topic: topic, Channel: "down"}
	a.connect(t, pkg, url, sid, strings.Join(peers, ","), flowgw.Permit{Topic: topic, Channel: "up", Audience: peers})

	book := installExample(t, a.h, "notebook")
	enabledPlugin(t, a.h, book, true)
	w := awaitWorkspace(t, a.h, func(w Workspace) bool { return len(w.Streams) == 1 })
	source := w.Streams[0].ID
	local := selectDisplay(t, a.h, source)
	write := func(text string) {
		t.Helper()
		pluginEvent(t, a.h, book, map[string]string{"write": text})
		awaitWorkspace(t, a.h, func(Workspace) bool { return local.has(text) })
	}
	request := func(u *linkUser, old RequestInfo) RequestInfo {
		t.Helper()
		w := awaitWorkspace(t, a.h, func(w Workspace) bool {
			req := getPlugin(w, link).Requests
			return len(req) == 1 && req[0].Revision != old.Revision && !req[0].Pending &&
				strings.Contains(req[0].Target, u.id.ID())
		})
		r := getPlugin(w, link).Requests[0]
		if !strings.Contains(r.Target, b.id.ID()) || r.Stream != 0 || r.Input != 0 {
			t.Fatalf("新请求缺少原接收者或已带有绑定 %+v", r)
		}
		if streams := u.h.snapshot().Streams; len(streams) != 0 {
			t.Fatalf("选择来源前已开放接收流 %+v", streams)
		}
		// 即使端口换了，也要用新端口单独验证旧版本无效。
		if old.Revision != 0 && (bindStream(a.h, link, old.Port.ID, old.Revision, source) == nil ||
			bindStream(a.h, link, r.Port.ID, old.Revision, source) == nil) {
			t.Fatalf("新请求 %+v 仍能使用旧授权 %+v", r, old)
		}
		return r
	}
	approve := func(u *linkUser, old RequestInfo, step string) RequestInfo {
		t.Helper()
		r := request(u, old)
		write(step + "，仅本机可见")
		if len(u.h.snapshot().Streams) != 0 {
			t.Fatalf("%s重新授权前已开放接收流", step)
		}
		mustPlugin(t, bindStream(a.h, link, r.Port.ID, r.Revision, source))
		bound := awaitLinkBinding(t, a.h)
		if bound.Stream != source || bound.Input != source {
			t.Fatalf("%s未绑定原来的本机输入 %+v", step, bound)
		}
		return bound
	}
	received := func(u *linkUser) uint64 {
		t.Helper()
		w := awaitWorkspace(t, u.h, func(w Workspace) bool { return len(w.Streams) == 1 })
		s := w.Streams[0]
		if !s.Received || s.Source != a.id.ID() || s.Track != topic.Source.Track {
			t.Fatalf("收到的来源不符 %+v", s)
		}
		return s.ID
	}
	check := func(d displayTest, text string, count int) {
		t.Helper()
		awaitWorkspace(t, d.h, func(Workspace) bool { return d.has(text) })
		if lines := d.lines(); len(lines) != count {
			t.Fatalf("收到 %q 时混入旧字幕或丢失原有字幕 %+v", text, lines)
		}
	}

	b.connect(t, pkg, url, sid, a.id.ID(), down)
	reader := installReader(t, b.h)
	enabledPlugin(t, b.h, reader, true)
	remote := displayTest{h: b.h, ref: testView(t, b.h, reader)}
	resume := func(old RequestInfo, action, step string) RequestInfo {
		t.Helper()
		awaitWorkspace(t, a.h, func(w Workspace) bool {
			p := getPlugin(w, link)
			return p.Running && len(p.Requests) == 0
		})
		awaitWorkspace(t, b.h, func(w Workspace) bool {
			return getPlugin(w, link).Running && len(w.Streams) == 0
		})
		pluginEvent(t, b.h, link, action)
		bound := approve(b, old, step)
		id := received(b)
		view, err := b.h.viewData(remote.ref)
		mustPlugin(t, err)
		if id == remote.stream || len(view.Streams) != 0 {
			t.Fatalf("%s沿用了旧流或显示授权 %+v", step, view.Streams)
		}
		remote.stream = id
		mustPlugin(t, b.h.viewSource(remote.ref, id, true))
		write(step)
		check(remote, step, 1)
		return bound
	}

	pending := request(b, RequestInfo{})
	pluginEvent(t, b.h, link, "disconnect")
	first := resume(pending, "connect", "等待绑定时断开后重连")
	pluginEvent(t, b.h, link, "disconnect")
	second := resume(first, "connect", "传输中断开后重连")
	mustPlugin(t, bindStream(a.h, link, second.Port.ID, second.Revision, 0))
	third := resume(second, "retry", "宿主撤权后重试")

	// 新成员也在凭证受众内，仍需为新的接收名单重新选择同一个输入。
	c.connect(t, pkg, url, sid, a.id.ID(), down)
	expanded := request(c, third)
	// 另一路字幕能通过宿主的类型检查，插件应拒绝将它接到原上行并重新申请。
	a.h.mu.Lock()
	other := a.h.openStream(StreamInfo{Kind: "captions"}, routing.Source{})
	a.h.mu.Unlock()
	mustPlugin(t, bindStream(a.h, link, expanded.Port.ID, expanded.Revision, other.ID))
	approve(c, expanded, "新成员加入")
	joined := selectDisplay(t, c.h, received(c))
	write("共同接收")
	check(remote, "共同接收", 2)
	check(joined, "共同接收", 1)
}
