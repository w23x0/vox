//go:build linux

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func mustPlugin(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testHost(t *testing.T, root string) *pluginHost {
	t.Helper()
	h := newPluginHost(t.Context(), root, func(string, any) {})
	h.start()
	t.Cleanup(h.close)
	return h
}
func installExample(t *testing.T, h *pluginHost, dir string) string {
	t.Helper()
	if !filepath.IsAbs(dir) {
		dir = filepath.Join("..", "plugins", dir)
	}
	path, err := filepath.Abs(dir)
	mustPlugin(t, err)
	id, err := h.install(path)
	mustPlugin(t, err)
	return id
}
func enabledPlugin(t *testing.T, h *pluginHost, id string, v bool) {
	t.Helper()
	mustPlugin(t, h.configure(id, &v, nil, false))
}
func awaitWorkspace(t *testing.T, h *pluginHost, check func(Workspace) bool) Workspace {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; {
		w := h.snapshot()
		if check(w) {
			return w
		}
		if time.Now().After(end) {
			data, _ := json.Marshal(w)
			t.Fatalf("界面状态未到达预期 %s", data)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func getPlugin(w Workspace, id string) PluginState {
	for _, s := range w.Plugins {
		if s.Manifest.ID == id {
			return s
		}
	}
	return PluginState{}
}
func bindPlugin(t *testing.T, h *pluginHost, id string, stream uint64) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) > 0 })
	r := getPlugin(w, id).Requests[0]
	mustPlugin(t, h.bind(id, r.Port.ID, r.Revision, stream))
	return getPlugin(h.snapshot(), id).Requests[0]
}
func hasCaption(w Workspace, want string) bool {
	n := len(w.Overlay.Lines)
	return n > 0 && w.Overlay.Lines[n-1].Text == want
}

func TestInstalledPluginLifecycle(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	id := installExample(t, h, "notebook")
	if h.snapshot().Plugins[0].Running {
		t.Fatal("安装后不应运行")
	}
	enabledPlugin(t, h, id, true)
	w := awaitWorkspace(t, h, func(w Workspace) bool { return w.Plugins[0].Page != nil && len(w.Streams) == 1 })
	s := w.Streams[0].ID
	mustPlugin(t, h.setOverlay(s))
	req := bindPlugin(t, h, id, s)
	mustPlugin(t, h.action(id, "write", "第一句"))
	awaitWorkspace(t, h, func(w Workspace) bool {
		return hasCaption(w, "第一句") && len(w.Plugins[0].Page.Rows) == 1 && w.Plugins[0].Page.Rows[0].Label == "我"
	})
	mustPlugin(t, h.action(id, "new", ""))
	awaitWorkspace(t, h, func(w Workspace) bool {
		return len(w.Streams) == 1 && w.Streams[0].ID != s && w.Overlay.Stream == 0 && w.Plugins[0].Requests[0].Stream == 0
	})
	if h.bind(id, req.Port.ID, req.Revision, s) == nil {
		t.Fatal("复用了上一场的授权")
	}
	mustPlugin(t, h.pause(true))
	h.close()
	h2 := testHost(t, root)
	awaitWorkspace(t, h2, func(w Workspace) bool {
		return w.Paused && len(w.Plugins[0].Requests) == 1 && w.Plugins[0].Requests[0].Stream == 0 && len(w.Overlay.Lines) == 0
	})
	mustPlugin(t, h2.configure(id, nil, nil, true))
	if len(h2.snapshot().Streams) != 0 {
		t.Fatal("插件移除后仍有流")
	}
}

func TestPluginPackageAndPermissions(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	pkg := t.TempDir()
	m := plugin.Manifest{Version: 1, ID: "x", Name: "Test", Entry: "../escape"}
	write := func() {
		b, _ := json.Marshal(m)
		mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), b, 0600))
	}
	write()
	if _, err := h.install(pkg); err == nil {
		t.Fatal("目录穿越")
	}
	m.Entry = "program"
	write()
	mustPlugin(t, os.Symlink("/bin/false", filepath.Join(pkg, "program")))
	if _, err := h.install(pkg); err == nil {
		t.Fatal("跟随了外部符号链接")
	}
	mustPlugin(t, os.WriteFile(h.config(), []byte("{broken"), 0600))
	h2 := testHost(t, root)
	if !h2.snapshot().Paused || h2.pause(false) == nil {
		t.Fatal("损坏配置仍可启用外发")
	}
	b, _ := os.ReadFile(h.config())
	if string(b) != "{broken" {
		t.Fatal("覆盖了损坏的配置")
	}
}

func linkPackage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	manifest, err := os.ReadFile("../plugins/link/plugin.json")
	mustPlugin(t, err)
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "plugin.json"), manifest, 0600))
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "voxlink"), "../plugins/link")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(data))
	}
	return dir
}

type linkUser struct {
	h    *pluginHost
	id   *stream.Identity
	root string
}

func newLinkUser(t *testing.T) *linkUser {
	root := t.TempDir()
	id, err := stream.LoadOrCreateIdentity(filepath.Join(root, "identity"))
	mustPlugin(t, err)
	return &linkUser{testHost(t, root), id, root}
}
func (u linkUser) connect(t *testing.T, pkg, url string, server *stream.Identity, peer string, permit flowgw.Permit) {
	t.Helper()
	expiry := time.Now().Add(10 * time.Minute)
	m, err := (flowgw.Membership{Session: permit.Topic.Source.Session, Peers: []string{peer}}).Issue(server, u.id.ID(), expiry)
	mustPlugin(t, err)
	p, err := permit.Issue(server, u.id.ID(), expiry)
	mustPlugin(t, err)
	session := filepath.Join(u.root, "room.session")
	mustPlugin(t, os.WriteFile(session, []byte(m.String()), 0600))
	mustPlugin(t, os.WriteFile(filepath.Join(u.root, "room.flow"), []byte(p.String()), 0600))
	id := installExample(t, u.h, pkg)
	on := true
	settings := map[string]string{"url": url, "identity": filepath.Join(u.root, "identity"), "session": session, "flows": u.root, "rate": "16000"}
	mustPlugin(t, u.h.configure(id, &on, settings, false))
	awaitWorkspace(t, u.h, func(w Workspace) bool { return getPlugin(w, id).Page != nil })
	mustPlugin(t, u.h.action(id, "connect", ""))
	awaitWorkspace(t, u.h, func(w Workspace) bool {
		page := getPlugin(w, id).Page
		return page != nil && page.Title == "协作已连接"
	})
}

func TestPluginsShareOneResult(t *testing.T) {
	pkg := linkPackage(t)
	sid, err := stream.NewIdentity()
	mustPlugin(t, err)
	node := &nodegw.Server{Identity: sid}
	gateway := &flowgw.Server{Relay: true, Check: node.Check}
	node.Session, node.Flow = gateway.ServeSession, gateway.ServeFlow
	server := httptest.NewServer(nodegw.Handler(node))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	a, b := newLinkUser(t), newLinkUser(t)
	topic := flowgw.Topic{Source: routing.Source{Session: "meeting", Origin: a.id.ID(), Track: "typed"}, Info: routing.Info{Kind: routing.Captions}}
	a.connect(t, pkg, url, sid, b.id.ID(), flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id.ID()}})
	b.connect(t, pkg, url, sid, a.id.ID(), flowgw.Permit{Topic: topic, Channel: "down"})
	id := installExample(t, a.h, "notebook")
	enabledPlugin(t, a.h, id, true)
	enabledPlugin(t, b.h, installExample(t, b.h, "notebook"), true)
	aw := awaitWorkspace(t, a.h, func(w Workspace) bool { return len(w.Streams) == 1 && getPlugin(w, id).Page != nil })
	bw := awaitWorkspace(t, b.h, func(w Workspace) bool { return len(w.Streams) == 2 })
	local := aw.Streams[0].ID
	var remote uint64
	for _, s := range bw.Streams {
		if s.Received {
			remote = s.ID
		}
	}
	if remote == 0 {
		t.Fatal("接收内容与本机来源混淆")
	}
	mustPlugin(t, a.h.setOverlay(local))
	mustPlugin(t, b.h.setOverlay(remote))
	bindPlugin(t, b.h, id, remote)
	bindPlugin(t, a.h, "vox.link", local)
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustPlugin(t, err)
	defer udp.Close()
	checkUDP := func(want string) {
		t.Helper()
		b := make([]byte, 4096)
		udp.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := udp.Read(b)
		mustPlugin(t, err)
		if !bytes.HasPrefix(b[:n], []byte("/chatbox/input")) || !bytes.Contains(b[:n], []byte(want)) {
			t.Fatalf("错误的公开消息 %q", b[:n])
		}
	}
	write := func(s string) {
		t.Helper()
		mustPlugin(t, a.h.action(id, "write", s))
		awaitWorkspace(t, a.h, func(w Workspace) bool { return hasCaption(w, s) })
	}
	mustPlugin(t, a.h.pause(true))
	osc := installExample(t, a.h, "osc")
	on := true
	mustPlugin(t, a.h.configure(osc, &on, map[string]string{"port": strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)}, false))
	bindPlugin(t, a.h, osc, local)
	write("不发送")
	mustPlugin(t, a.h.pause(false))
	write("公开和私人")
	checkUDP("公开和私人")
	bw = awaitWorkspace(t, b.h, func(w Workspace) bool {
		return hasCaption(w, "公开和私人") && len(getPlugin(w, id).Page.Rows) == 1
	})
	if len(bw.Overlay.Lines) != 1 {
		t.Fatal("暂停时的旧内容被补发")
	}
	mustPlugin(t, a.h.pause(true))
	write("只在本机")
	mustPlugin(t, a.h.pause(false))
	write("恢复")
	checkUDP("恢复")
	awaitWorkspace(t, b.h, func(w Workspace) bool { return hasCaption(w, "恢复") })
	enabledPlugin(t, a.h, osc, false)
	enabledPlugin(t, b.h, id, false)
	write("只有私人")
	bw = awaitWorkspace(t, b.h, func(w Workspace) bool { return hasCaption(w, "只有私人") })
	if len(bw.Overlay.Lines) != 3 || bw.Overlay.Stream != remote {
		t.Fatal("停用其他插件影响了接收")
	}
	mustPlugin(t, b.h.setOverlay(0))
	mustPlugin(t, b.h.setOverlay(remote))
	if !hasCaption(b.h.snapshot(), "只有私人") {
		t.Fatal("重开悬浮窗丢失原字幕")
	}
	enabledPlugin(t, a.h, id, false)
	awaitWorkspace(t, a.h, func(w Workspace) bool { return len(w.Streams) == 0 && getPlugin(w, "vox.link").Running })
}

func TestRevokedPluginDoesNotDrainQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newPluginHost(ctx, t.TempDir(), func(string, any) {})
	p := &installed{}
	r := &process{p: p, ctx: ctx, cancel: cancel, out: make(chan delivery, 4), requests: map[string]*subscription{}}
	p.run = r
	h.plugins["private"] = p
	s := &subscription{port: plugin.Port{ID: "dest", Scope: plugin.Private}, stream: 1}
	r.requests["dest"] = s
	h.deliver(r, s, &liveStream{StreamInfo: StreamInfo{ID: 1}}, json.RawMessage(`"不能补发"`))
	mustPlugin(t, h.pause(true))
	mustPlugin(t, h.pause(false))
	reader, writer, err := os.Pipe()
	mustPlugin(t, err)
	defer reader.Close()
	done := make(chan struct{})
	go func() { h.write(r, writer); close(done) }()
	dec := json.NewDecoder(reader)
	for range 2 {
		var msg plugin.Message
		mustPlugin(t, dec.Decode(&msg))
		if msg.Op != "pause" {
			t.Fatal("恢复时发送了排队的旧内容")
		}
	}
	cancel()
	<-done
}
