//go:build linux

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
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
			t.Fatalf("宿主状态未到达预期 %s", data)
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

// bindStream 直接把一路现成内容接给插件，stream 为 0 时撤销。
func bindStream(h *pluginHost, id, port string, revision, stream uint64) error {
	ref := requestRef{id, port, revision}
	if stream == 0 {
		return h.revoke(ref)
	}
	h.mu.Lock()
	s := h.streams[stream]
	h.mu.Unlock()
	if s == nil {
		return errors.New("没有这一路内容")
	}
	return h.bind(ref, s, nil, "")
}

// routePlugin 像窗口那样给插件唯一的一项需求选来源。
func routePlugin(t *testing.T, c *Core, id, source string) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, c.plugins, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 })
	r := getPlugin(w, id).Requests[0]
	mustPlugin(t, c.setRoute(routeChoice{ID: id, Port: r.Port.ID, Revision: r.Revision, Source: source}))
	return getPlugin(c.plugins.snapshot(), id).Requests[0]
}

func bindPlugin(t *testing.T, h *pluginHost, id string, stream uint64) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) > 0 })
	r := getPlugin(w, id).Requests[0]
	mustPlugin(t, bindStream(h, id, r.Port.ID, r.Revision, stream))
	return getPlugin(h.snapshot(), id).Requests[0]
}
func awaitLinkBinding(t *testing.T, h *pluginHost) RequestInfo {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool {
		rs := getPlugin(w, "vox.link").Requests
		return len(rs) == 1 && rs[0].Stream != 0 && !rs[0].Pending
	})
	return getPlugin(w, "vox.link").Requests[0]
}

func testView(t *testing.T, h *pluginHost, id string) ViewRef {
	t.Helper()
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Views) != 0 })
	return getPlugin(w, id).Views[0].ViewRef
}
func pluginEvent(t *testing.T, h *pluginHost, id string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	mustPlugin(t, err)
	mustPlugin(t, h.viewEvent(testView(t, h, id), data))
}
func readBook(h *pluginHost, w Workspace, id string) []contract.Caption {
	info := getPlugin(w, id)
	if len(info.Views) == 0 {
		return nil
	}
	d, _ := h.viewData(info.Views[0].ViewRef)
	var book struct{ Items []contract.Caption }
	_ = json.Unmarshal(d.Value, &book)
	return book.Items
}

type displayTest struct {
	h      *pluginHost
	ref    ViewRef
	stream uint64
}

func selectDisplay(t *testing.T, h *pluginHost, stream uint64) displayTest {
	t.Helper()
	id := installReader(t, h)
	enabledPlugin(t, h, id, true)
	ref := testView(t, h, id)
	mustPlugin(t, h.viewSource(ref, stream, true))
	return displayTest{h, ref, stream}
}
func (d displayTest) lines() []contract.Caption {
	v, _ := d.h.viewData(d.ref)
	var out []contract.Caption
	for _, s := range v.Streams {
		if s.ID != d.stream {
			continue
		}
		for _, sample := range s.Samples {
			var c contract.Caption
			if json.Unmarshal(sample.Value, &c) == nil {
				out = append(out, c)
			}
		}
	}
	return out
}
func (d displayTest) has(want string) bool {
	lines := d.lines()
	return len(lines) > 0 && lines[len(lines)-1].Text == want
}

func TestInstalledPluginLifecycle(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	id := installExample(t, h, "notebook")
	if getPlugin(h.snapshot(), id).Running {
		t.Fatal("安装后不应运行")
	}
	enabledPlugin(t, h, id, true)
	w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 && len(w.Streams) == 1 })
	s := w.Streams[0].ID
	display := selectDisplay(t, h, s)
	req := bindPlugin(t, h, id, s)
	pluginEvent(t, h, id, map[string]string{"write": "第一句"})
	awaitWorkspace(t, h, func(w Workspace) bool {
		items := readBook(h, w, id)
		return display.has("第一句") && len(items) == 1 && items[0].Speaker == "我"
	})
	pluginEvent(t, h, id, map[string]bool{"new": true})
	awaitWorkspace(t, h, func(w Workspace) bool {
		return len(w.Streams) == 1 && w.Streams[0].ID != s && len(display.lines()) == 0 && getPlugin(w, id).Requests[0].Stream == 0
	})
	if bindStream(h, id, req.Port.ID, req.Revision, s) == nil {
		t.Fatal("复用了上一场的授权")
	}
	mustPlugin(t, h.pause(true))
	h.close()
	h2 := testHost(t, root)
	awaitWorkspace(t, h2, func(w Workspace) bool {
		book := getPlugin(w, id)
		reader := getPlugin(w, display.ref.ID)
		return w.Paused && len(book.Requests) == 1 && book.Requests[0].Stream == 0 &&
			len(reader.Views) == 1 && len(reader.Views[0].Streams) == 0
	})
	mustPlugin(t, h2.configure(id, nil, nil, true))
	if len(h2.snapshot().Streams) != 0 {
		t.Fatal("插件移除后仍有流")
	}
}

// 插件报错退出时，用户要能看到它自己说的原因，改好设置就能再启动。
func TestPluginExitReason(t *testing.T) {
	h := testHost(t, t.TempDir())
	id := installExample(t, h, "osc")
	settings := map[string]string{"language": "en", "model": pluginModel, "port": "abc"}
	on := true
	mustPlugin(t, h.configure(id, &on, settings, false))
	w := awaitWorkspace(t, h, func(w Workspace) bool { return !getPlugin(w, id).Running })
	if p := getPlugin(w, id).Problem; !strings.Contains(p, "abc") || strings.Contains(p, "Traceback") {
		t.Fatalf("没有说明插件为什么退出：%q", p)
	}
	settings["port"] = "9000"
	mustPlugin(t, h.configure(id, nil, settings, false))
	w = awaitWorkspace(t, h, func(w Workspace) bool { return getPlugin(w, id).Ready })
	if getPlugin(w, id).Problem != "" {
		t.Fatal("改好以后还留着旧的问题")
	}
}

// 必填的设置没填时不启动，也不留下半启用的状态。
func TestRequiredSettings(t *testing.T) {
	h := testHost(t, t.TempDir())
	pkg := t.TempDir()
	raw := `{"version":1,"id":"test.required","name":"要填地址","views":[{"id":"v","name":"页","accepts":["text"]}],
		"settings":[{"id":"url","label":"地址","required":true},{"id":"note","label":"备注"}]}`
	mustPlugin(t, os.WriteFile(filepath.Join(pkg, "plugin.json"), []byte(raw), 0600))
	id := installExample(t, h, pkg)
	on := true
	if err := h.configure(id, &on, nil, false); err == nil || !strings.Contains(err.Error(), "地址") {
		t.Fatal("没有说明缺哪一项", err)
	}
	if p := getPlugin(h.snapshot(), id); p.Enabled || p.Running {
		t.Fatal("没填完就启用了")
	}
	mustPlugin(t, h.configure(id, &on, map[string]string{"url": "a", "note": ""}, false))
	if h.configure(id, nil, map[string]string{"url": " ", "note": ""}, false) == nil {
		t.Fatal("使用中清掉了必填项")
	}
	if p := getPlugin(h.snapshot(), id); !p.Running || p.Settings["url"] != "a" {
		t.Fatal("拒绝以后没有保留原来的设置")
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
	for _, name := range []string{"plugin.json", "link.html", "link.css", "link.js"} {
		b, err := os.ReadFile("../plugins/link/" + name)
		mustPlugin(t, err)
		mustPlugin(t, os.WriteFile(filepath.Join(dir, name), b, 0600))
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "voxlink"), "../plugins/link")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(data))
	}
	return dir
}

// pluginModel 是自带插件支持的第一个翻译模型，测试里换成假的。
const pluginModel = "qwen3.8-livetranslate-flash-realtime"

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
	m, err := (flowgw.Membership{Session: permit.Topic.Source.Session, Peers: strings.Split(peer, ",")}).Issue(server, u.id.ID(), expiry)
	mustPlugin(t, err)
	p, err := permit.Issue(server, u.id.ID(), expiry)
	mustPlugin(t, err)
	session := filepath.Join(u.root, "room.session")
	mustPlugin(t, os.WriteFile(session, []byte(m.String()), 0600))
	mustPlugin(t, os.WriteFile(filepath.Join(u.root, "room.flow"), []byte(p.String()), 0600))
	id := installExample(t, u.h, pkg)
	on := true
	settings := map[string]string{"url": url, "identity": filepath.Join(u.root, "identity"), "session": session, "flows": u.root, "rate": "16000", "model": pluginModel}
	mustPlugin(t, u.h.configure(id, &on, settings, false))
	ref := testView(t, u.h, id)
	pluginEvent(t, u.h, id, "connect")
	awaitWorkspace(t, u.h, func(Workspace) bool {
		d, _ := u.h.viewData(ref)
		var panel struct{ Phase string }
		return json.Unmarshal(d.Value, &panel) == nil && panel.Phase == "connected"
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
	aw := awaitWorkspace(t, a.h, func(w Workspace) bool { return len(w.Streams) == 1 && getPlugin(w, id).Ready })
	local := aw.Streams[0].ID
	bindPlugin(t, a.h, "vox.link", local)
	bw := awaitWorkspace(t, b.h, func(w Workspace) bool { return len(w.Streams) == 2 })
	var remote uint64
	for _, s := range bw.Streams {
		if s.Received {
			remote = s.ID
		}
	}
	if remote == 0 {
		t.Fatal("接收内容与本机来源混淆")
	}
	ad := selectDisplay(t, a.h, local)
	bd := selectDisplay(t, b.h, remote)
	bindPlugin(t, b.h, id, remote)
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
		pluginEvent(t, a.h, id, map[string]string{"write": s})
		awaitWorkspace(t, a.h, func(w Workspace) bool { return ad.has(s) })
	}
	mustPlugin(t, a.h.pause(true))
	osc := installExample(t, a.h, "osc")
	on := true
	mustPlugin(t, a.h.configure(osc, &on, map[string]string{"language": "", "model": pluginModel, "port": strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)}, false))
	bindPlugin(t, a.h, osc, local)
	write("不发送")
	mustPlugin(t, a.h.pause(false))
	write("公开和私人")
	checkUDP("公开和私人")
	awaitWorkspace(t, b.h, func(w Workspace) bool {
		return bd.has("公开和私人") && len(readBook(b.h, w, id)) == 1
	})
	if len(bd.lines()) != 1 {
		t.Fatal("暂停时的旧内容被补发")
	}
	mustPlugin(t, a.h.pause(true))
	write("只在本机")
	mustPlugin(t, a.h.pause(false))
	write("恢复")
	checkUDP("恢复")
	awaitWorkspace(t, b.h, func(w Workspace) bool { return bd.has("恢复") })
	enabledPlugin(t, a.h, osc, false)
	enabledPlugin(t, b.h, id, false)
	write("只有私人")
	awaitWorkspace(t, b.h, func(w Workspace) bool { return bd.has("只有私人") })
	if len(bd.lines()) != 3 {
		t.Fatal("停用其他插件影响了接收")
	}
	mustPlugin(t, b.h.viewSource(bd.ref, bd.stream, false))
	mustPlugin(t, b.h.viewSource(bd.ref, remote, true))
	if !bd.has("只有私人") {
		t.Fatal("重新接入显示插件时丢失原字幕")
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

// 由测试显式提交每个帧，便于区分暂停前后产生的内容。
type collaborationRecorder struct {
	Recorder
	put func([]byte)
	on  atomic.Bool
}

func (r *collaborationRecorder) Record(device string, rate int, put func([]byte)) (func() error, error) {
	r.put = put
	r.on.Store(true)
	return func() error { r.on.Store(false); return nil }, nil
}
func (*collaborationRecorder) Close() {}

func TestDesktopSharedTranslation(t *testing.T) {
	noPortal(t)
	pkg := linkPackage(t)
	service, _ := newCore(t)
	defer service.Close()
	useModels(t, service, liveModels("live"))
	translator, err := captiongw.NewTranslator(new(captiongw.Server), service.tenant, captiongw.TranslationPolicy{Service: []string{"live"}, MaxConcurrent: 1, MaxCalls: 1, MaxSessionSeconds: 30, MaxAudioSeconds: 30}, nil)
	mustPlugin(t, err)
	sid, err := stream.NewIdentity()
	mustPlugin(t, err)
	node := &nodegw.Server{Identity: sid}
	gateway := &flowgw.Server{Processor: translator, Check: node.Check}
	node.Session, node.Flow = gateway.ServeSession, gateway.ServeFlow
	server := httptest.NewServer(nodegw.Handler(node))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	client, dir := newCore(t)
	defer client.Close()
	mic := &collaborationRecorder{}
	client.recorder = mic
	client.Start()
	identity, err := stream.LoadOrCreateIdentity(filepath.Join(dir, "identity"))
	mustPlugin(t, err)
	a := &linkUser{client.plugins, identity, dir}
	b, c := newLinkUser(t), newLinkUser(t)
	peers := []string{b.id.ID(), c.id.ID()}
	topic := flowgw.Topic{Source: routing.Source{Session: "meeting", Origin: a.id.ID(), Track: "mic"}, Info: routing.Info{Kind: routing.Captions, Language: "zh"}}
	before := listenTestCalls.Load()
	a.connect(t, pkg, url, sid, strings.Join(peers, ","), flowgw.Permit{Topic: topic, Channel: "up", Audience: peers, Process: &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}})
	displays := map[*linkUser]displayTest{}
	for _, u := range []*linkUser{b, c} {
		u.connect(t, pkg, url, sid, a.id.ID(), flowgw.Permit{Topic: topic, Channel: "down"})
	}
	awaitWorkspace(t, a.h, func(w Workspace) bool {
		rs := getPlugin(w, "vox.link").Requests
		return len(rs) == 1 && strings.Contains(rs[0].Target, b.id.ID()) && strings.Contains(rs[0].Target, c.id.ID())
	})
	mustPlugin(t, a.h.pause(true))
	r := routePlugin(t, client, "vox.link", "microphone")
	if r.Port.Kind != "voice" || !strings.Contains(r.Target, "服务方额度") {
		t.Fatal("缺少原声或费用提示")
	}
	for _, u := range []*linkUser{b, c} {
		w := awaitWorkspace(t, u.h, func(w Workspace) bool { return len(w.Streams) == 1 })
		displays[u] = selectDisplay(t, u.h, w.Streams[0].ID)
	}
	awaitLinkBinding(t, a.h)
	mic.put([]byte{1, 2})
	if listenTestCalls.Load() != before {
		t.Fatal("未经准许就启动了模型")
	}
	mustPlugin(t, a.h.pause(false))
	mic.put([]byte{3, 4})
	for _, u := range []*linkUser{b, c} {
		d := displays[u]
		awaitWorkspace(t, u.h, func(Workspace) bool { return d.has("下一句") })
		if items := d.lines(); len(items) != 2 || items[0].Text != "定稿" {
			t.Fatal("冻结的字幕被重复交付")
		}
	}
	reader := installExample(t, b.h, "notebook")
	enabledPlugin(t, b.h, reader, true)
	bd := displays[b]
	stream := bd.stream
	bindPlugin(t, b.h, reader, stream)
	mustPlugin(t, b.h.viewSource(bd.ref, bd.stream, false))
	awaitWorkspace(t, b.h, func(w Workspace) bool { return len(readBook(b.h, w, reader)) == 2 })
	enabledPlugin(t, b.h, reader, false)
	mustPlugin(t, b.h.viewSource(bd.ref, stream, true))
	if !bd.has("下一句") || listenTestCalls.Load() != before+1 {
		t.Fatal("切换显示时没有复用已有翻译")
	}
	enabledPlugin(t, b.h, "vox.link", false)
	if len(service.tenant.Sessions()) != 1 {
		t.Fatal("单人退出中断了共享翻译")
	}
	enabledPlugin(t, c.h, "vox.link", false)
	awaitWorkspace(t, a.h, func(w Workspace) bool {
		return len(service.tenant.Sessions()) == 0 && len(getPlugin(w, "vox.link").Requests) == 0
	})
	awaitWorkspace(t, a.h, func(w Workspace) bool { return len(w.Streams) == 0 && !mic.on.Load() })
}

// 服务只中继字幕，译文由发送方用插件写明的模型在本机翻。本机便笺看的是同一份译文，
// 不重复调用。远端退出只撤回它自己那份。
func TestLinkTranslatesLocally(t *testing.T) {
	noPortal(t)
	pkg := linkPackage(t)
	sid, err := stream.NewIdentity()
	mustPlugin(t, err)
	node := &nodegw.Server{Identity: sid}
	relay := &flowgw.Server{Relay: true, Check: node.Check}
	node.Session, node.Flow = relay.ServeSession, relay.ServeFlow
	server := httptest.NewServer(nodegw.Handler(node))
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	c, dir := newCore(t)
	defer c.Close()
	mic := &collaborationRecorder{}
	c.recorder = mic
	useModels(t, c, liveModels(pluginModel))
	c.Start()
	id, err := stream.LoadOrCreateIdentity(filepath.Join(dir, "identity"))
	mustPlugin(t, err)
	a, b, late := linkUser{c.plugins, id, dir}, newLinkUser(t), newLinkUser(t)
	topic := flowgw.Topic{Source: routing.Source{Session: "room", Origin: id.ID(), Track: "mic", Utterance: "sentence-1"}, Info: routing.Info{Kind: routing.Captions, Language: "zh"}}
	peers := []string{b.id.ID(), late.id.ID()}
	a.connect(t, pkg, url, sid, strings.Join(peers, ","), flowgw.Permit{Topic: topic, Channel: "up", Audience: peers})
	b.connect(t, pkg, url, sid, id.ID(), flowgw.Permit{Topic: topic, Channel: "down"})
	awaitWorkspace(t, a.h, func(w Workspace) bool { return len(getPlugin(w, "vox.link").Requests) == 1 })

	// 自己先看着译文，留下这一路来源的耗时样本。
	before := listenTestCalls.Load()
	mustPlugin(t, a.h.setPersonalLanguage("zh"))
	book := installExample(t, a.h, "notebook")
	enabledPlugin(t, a.h, book, true)
	own := routePlugin(t, c, book, "microphone")
	a.h.mu.Lock()
	var source *liveStream
	for _, s := range a.h.streams {
		if s.Microphone {
			source = s
		}
	}
	call := source.translations[0]
	source.samples.Record(call.output("captions").sampleKey(), nil, time.Now(), routing.Timing{First: timingMS(15), Final: timingMS(70)})
	a.h.mu.Unlock()
	if len(b.h.snapshot().Streams) != 0 {
		t.Fatal("没给协作选来源，接收方就已开流")
	}

	routePlugin(t, c, "vox.link", "microphone")
	bound := awaitLinkBinding(t, a.h)
	if bound.Stream != own.Stream || bound.Model != pluginModel {
		t.Fatal("没有共用本机正在翻的那一份", bound, own)
	}
	bw := awaitWorkspace(t, b.h, func(w Workspace) bool { return len(w.Streams) == 1 })
	display := selectDisplay(t, b.h, bw.Streams[0].ID)
	timing := checkLinkTiming(t, b.h)
	b.h.mu.Lock()
	remote := b.h.streams[bw.Streams[0].ID].elapsed()
	b.h.mu.Unlock()
	if remote != timing || bw.Streams[0].Utterance != "sentence-1" {
		t.Fatal("接收端丢了发言编号或已有耗时", remote, timing)
	}

	late.connect(t, pkg, url, sid, id.ID(), flowgw.Permit{Topic: topic, Channel: "down"})
	var extra RequestInfo
	awaitWorkspace(t, a.h, func(w Workspace) bool {
		for _, req := range getPlugin(w, "vox.link").Requests {
			if req.Stream == 0 && strings.Contains(req.Target, late.id.ID()) {
				extra = req
				return true
			}
		}
		return false
	})
	if len(late.h.snapshot().Streams) != 0 {
		t.Fatal("没为新成员重新选来源就提前开流")
	}
	mustPlugin(t, c.setRoute(routeChoice{ID: "vox.link", Port: extra.Port.ID, Revision: extra.Revision, Source: "microphone"}))
	if joined := awaitLinkBinding(t, a.h); joined.Stream != bound.Stream || joined.Port.ID != extra.Port.ID {
		t.Fatal("新订阅没能接手同一处理", joined)
	}
	awaitWorkspace(t, late.h, func(w Workspace) bool { return len(w.Streams) == 1 })
	enabledPlugin(t, late.h, "vox.link", false)
	mic.put([]byte{1, 2})
	awaitWorkspace(t, b.h, func(Workspace) bool { return display.has("下一句") })
	if listenTestCalls.Load() != before+1 || len(c.tenant.Sessions()) != 1 {
		t.Fatal("重复调用模型")
	}
	enabledPlugin(t, b.h, "vox.link", false)
	awaitWorkspace(t, a.h, func(w Workspace) bool { return len(getPlugin(w, "vox.link").Requests) == 0 })
	if len(c.tenant.Sessions()) != 1 || !mic.on.Load() {
		t.Fatal("接收者离开中断了本机的翻译")
	}
	enabledPlugin(t, a.h, book, false)
	awaitWorkspace(t, a.h, func(w Workspace) bool {
		return len(c.tenant.Sessions()) == 0 && len(w.Streams) == 0 && !mic.on.Load()
	})
}

// 在真实进程的接收端检查协商结果和各段计时，不能仅凭宿主选到的本机模型断言。
func checkLinkTiming(t *testing.T, h *pluginHost) routing.Timing {
	t.Helper()
	ref := testView(t, h, "vox.link")
	var panel struct {
		Transfers []struct {
			Routes []struct {
				Reason       string
				Processing   []routing.Timing
				Transport    []routing.Delay
				Input, Total routing.Timing
			}
		}
	}
	awaitWorkspace(t, h, func(Workspace) bool {
		data, err := h.viewData(ref)
		return err == nil && json.Unmarshal(data.Value, &panel) == nil && len(panel.Transfers) == 1 && len(panel.Transfers[0].Routes) == 1
	})
	r := panel.Transfers[0].Routes[0]
	if r.Reason == "" || strings.Contains(r.Reason, pluginModel) ||
		len(r.Processing) != 1 || r.Processing[0].First != timingMS(15) || r.Processing[0].Final != timingMS(70) ||
		r.Input.First != timingMS(0) || len(r.Transport) != 2 || r.Transport[0].Basis != routing.Estimated || r.Transport[1].Basis != routing.Estimated {
		t.Fatal("协商没有选中预期的匿名本机处理或缺少分段", r)
	}
	net := r.Transport[0].Duration + r.Transport[1].Duration
	if r.Total.First != (routing.Delay{Duration: net + 15*time.Millisecond, Basis: routing.Estimated}) ||
		r.Total.Final != (routing.Delay{Duration: net + 70*time.Millisecond, Basis: routing.Estimated}) {
		t.Fatal("端到端耗时没有按实际步骤合计", r)
	}
	return r.Total
}
