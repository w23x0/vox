//go:build linux

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/exchange"
	serverside "github.com/w23x0/Vox/exchange/translator"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

const linkID = "vox.link"

// 一个只认名单的服务。插件是真实进程，经真实 WebSocket 连接。
type linkService struct {
	t       *testing.T
	pkg     string
	address string
	hub     *exchange.Server
	mu      sync.Mutex
	names   map[string]string // 设备 → 名字，不在里面的不让进
}

func newLinkService(t *testing.T) *linkService {
	id, err := stream.NewIdentity()
	mustPlugin(t, err)
	s := &linkService{t: t, pkg: linkPackage(t), names: map[string]string{}}
	s.hub = &exchange.Server{Identity: id, Enter: func(_ context.Context, device string, raw json.RawMessage) (exchange.Admission, error) {
		var c struct{ Session string }
		s.mu.Lock()
		defer s.mu.Unlock()
		if json.Unmarshal(raw, &c) != nil || s.names[device] == "" {
			return exchange.Admission{}, errors.New("不在名单里")
		}
		return exchange.Admission{Ticket: exchange.Ticket{Session: c.Session, Name: s.names[device]}, Until: time.Now().Add(time.Hour)}, nil
	}}
	web := httptest.NewServer(nodegw.Handler(&nodegw.Server{Identity: id, Enter: s.hub.ServeEnter, Session: s.hub.ServeSession, Flow: s.hub.ServeFlow}))
	t.Cleanup(web.Close)
	s.address = "ws" + strings.TrimPrefix(web.URL, "http") + "#" + id.ID()
	return s
}

func (s *linkService) admit(id *stream.Identity, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names[id.ID()] = name
}

type linkUser struct {
	*Core
	h   *pluginHost
	id  *stream.Identity
	mic *collaborationRecorder
}

type linkPanel struct {
	Phase, Message, Device string
	Receive                []string
	People                 []struct {
		Name      string
		Get, Give []struct {
			Sort, Language string
			On             bool
		}
	}
}

// user 起一个完整的 App 后台，设好自己的语言，打开协作连接。
func (s *linkService) user(name, language string) *linkUser {
	t := s.t
	t.Helper()
	c, _ := newCore(t)
	t.Cleanup(c.Close)
	u := &linkUser{Core: c, h: c.plugins, mic: &collaborationRecorder{}}
	c.recorder = u.mic
	useModels(t, c, liveModels(pluginModel))
	c.Start()
	var err error
	u.id, err = stream.LoadOrCreateIdentity(filepath.Join(u.h.root, "identity"))
	mustPlugin(t, err)
	mustPlugin(t, u.h.setPersonalLanguage(language))
	if name != "" {
		s.admit(u.id, name)
	}
	installExample(t, u.h, s.pkg)
	on := true
	mustPlugin(t, u.h.configure(linkID, &on, map[string]string{"address": s.address, "session": "game-1", "model": pluginModel}, false))
	return u
}

func (u *linkUser) panel(t *testing.T, check func(linkPanel) bool) linkPanel {
	t.Helper()
	ref := testView(t, u.h, linkID)
	var p linkPanel
	awaitWorkspace(t, u.h, func(Workspace) bool {
		d, _ := u.h.viewData(ref)
		p = linkPanel{}
		return json.Unmarshal(d.Value, &p) == nil && check(p)
	})
	return p
}

// request 等某个人要的那一份出现在 Vox 里。
func (u *linkUser) request(t *testing.T, who, language string, check func(RequestInfo) bool) RequestInfo {
	t.Helper()
	var found RequestInfo
	awaitWorkspace(t, u.h, func(w Workspace) bool {
		for _, r := range getPlugin(w, linkID).Requests {
			if strings.HasPrefix(r.Target, who) && r.Language == language && (check == nil || check(r)) {
				found = r
				return true
			}
		}
		return false
	})
	return found
}

func (u *linkUser) give(t *testing.T, r RequestInfo, source string) {
	t.Helper()
	mustPlugin(t, u.setRoute(routeChoice{ID: linkID, Port: r.Port.ID, Revision: r.Revision, Source: source}))
}

func (u *linkUser) hears(t *testing.T, from, language string) displayTest {
	t.Helper()
	w := awaitWorkspace(t, u.h, func(w Workspace) bool {
		return len(w.Streams) == 1 && w.Streams[0].Received && w.Streams[0].Speaker == from && w.Streams[0].Language == language
	})
	for _, p := range w.Plugins {
		if p.Manifest.ID != linkID && len(p.Views) == 1 {
			d := displayTest{u.h, p.Views[0].ViewRef, w.Streams[0].ID}
			mustPlugin(t, u.h.viewSource(d.ref, d.stream, true))
			return d
		}
	}
	return selectDisplay(t, u.h, w.Streams[0].ID)
}

// hearsAfter 一直让对方说话，直到这边收到。接通之前说的可能赶不上。
func (u *linkUser) hearsAfter(t *testing.T, from *linkUser, language string) displayTest {
	t.Helper()
	for range 50 {
		from.mic.put([]byte{3, 4})
		for _, s := range u.h.snapshot().Streams {
			if s.Received && s.Language == language {
				return u.hears(t, s.Speaker, language)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("没有收到")
	return displayTest{}
}

func attached(r RequestInfo) bool { return r.Stream != 0 }

// 每个人只设自己的语言。安选了麦克风以后，在安的电脑上翻好再给，几个人要一样的只翻一次、
// 只传一次。鲍勃中途改成英语，安不用再选一次，卡尔不受影响。
func TestLink(t *testing.T) {
	noPortal(t)
	s := newLinkService(t)
	ann, bob := s.user("安", "zh"), s.user("鲍勃", "zh")
	before := listenTestCalls.Load()
	r := ann.request(t, "鲍勃", "zh", nil)
	if r.Port.Scope != "private" || r.Port.Kind != "captions" || r.Stream != 0 || r.Target != "鲍勃" {
		t.Fatalf("%+v", r)
	}
	if ann.mic.on.Load() || len(bob.h.snapshot().Streams) != 0 {
		t.Fatal("没选来源就开始了")
	}
	ann.give(t, r, "microphone")
	ann.mic.put([]byte{1, 2})
	screen := bob.hears(t, "安", "zh")
	awaitWorkspace(t, bob.h, func(Workspace) bool { return screen.has("下一句") })
	bob.panel(t, func(p linkPanel) bool {
		return len(p.People) == 1 && p.People[0].Name == "安" && len(p.People[0].Get) == 1 && p.People[0].Get[0].On
	})
	ann.panel(t, func(p linkPanel) bool {
		return len(p.People) == 1 && len(p.People[0].Give) == 1 && p.People[0].Give[0].On
	})

	carl := s.user("卡尔", "zh")
	ann.give(t, ann.request(t, "卡尔", "zh", nil), "microphone")
	other := carl.hearsAfter(t, ann, "zh")
	if n := listenTestCalls.Load() - before; n != 1 {
		t.Fatalf("同样的译文翻了 %d 次", n)
	}
	if got := len(screen.lines()); got != 2 {
		t.Fatalf("鲍勃收到了重复的字幕 %d", got)
	}

	mustPlugin(t, bob.h.setPersonalLanguage("en"))
	if r := ann.request(t, "鲍勃", "en", attached); r.Source != "microphone" {
		t.Fatalf("换语言后来源没有接回 %+v", r)
	}
	bob.hearsAfter(t, ann, "en")
	if n := listenTestCalls.Load() - before; n != 2 {
		t.Fatalf("两种语言调了 %d 次", n)
	}
	if r := ann.request(t, "卡尔", "zh", nil); !attached(r) {
		t.Fatal("别人换语言影响了卡尔")
	}

	// 安停掉给鲍勃的，卡尔照常。鲍勃仍然想要，所以那一项还在等安。
	r = ann.request(t, "鲍勃", "en", attached)
	ann.give(t, r, "")
	awaitWorkspace(t, bob.h, func(w Workspace) bool { return len(w.Streams) == 0 })
	r = ann.request(t, "鲍勃", "en", func(r RequestInfo) bool { return !attached(r) })
	time.Sleep(300 * time.Millisecond)
	if r = ann.request(t, "鲍勃", "en", nil); attached(r) {
		t.Fatal("用户停掉的又自己接上了")
	}
	ann.mic.put([]byte{7, 8})
	if len(carl.h.snapshot().Streams) != 1 || other.stream != carl.h.snapshot().Streams[0].ID {
		t.Fatal("停掉一个人影响了另一个")
	}

	enabledPlugin(t, carl.h, linkID, false)
	awaitWorkspace(t, ann.h, func(w Workspace) bool { return len(getPlugin(w, linkID).Requests) == 1 })
	enabledPlugin(t, bob.h, linkID, false)
	awaitWorkspace(t, ann.h, func(w Workspace) bool {
		return len(getPlugin(w, linkID).Requests) == 0 && len(w.Streams) == 0 && !ann.mic.on.Load() && len(ann.tenant.Sessions()) == 0
	})
}

// 两个人要一样的语言，但安给他们选了不同的来源，不能串。
func TestLinkDifferentSources(t *testing.T) {
	noPortal(t)
	s := newLinkService(t)
	ann, bob, carl := s.user("安", "zh"), s.user("鲍勃", "zh"), s.user("卡尔", "zh")
	book := installExample(t, ann.h, "notebook")
	on := true
	mustPlugin(t, ann.h.configure(book, &on, map[string]string{"language": "zh", "speaker": "我", "model": pluginModel}, false))
	w := awaitWorkspace(t, ann.h, func(w Workspace) bool { return len(w.Streams) == 1 })
	ann.give(t, ann.request(t, "鲍勃", "zh", nil), "stream:"+strconv.FormatUint(w.Streams[0].ID, 10))
	ann.give(t, ann.request(t, "卡尔", "zh", nil), "microphone")
	pluginEvent(t, ann.h, book, map[string]string{"write": "打字给鲍勃"})
	ann.mic.put([]byte{1, 2})
	b, c := bob.hears(t, "安", "zh"), carl.hears(t, "安", "zh")
	awaitWorkspace(t, bob.h, func(Workspace) bool { return b.has("打字给鲍勃") })
	awaitWorkspace(t, carl.h, func(Workspace) bool { return c.has("下一句") })
	if b.has("下一句") || c.has("打字给鲍勃") {
		t.Fatal("两个来源串了")
	}
}

// 统一暂停管住所有外发，恢复后不补发，别的插件停用不影响协作。
func TestLinkPause(t *testing.T) {
	noPortal(t)
	s := newLinkService(t)
	ann, bob := s.user("安", "zh"), s.user("鲍勃", "zh")
	book, osc := installExample(t, ann.h, "notebook"), installExample(t, ann.h, "osc")
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustPlugin(t, err)
	defer udp.Close()
	on := true
	mustPlugin(t, ann.h.configure(book, &on, map[string]string{"language": "zh", "speaker": "我", "model": pluginModel}, false))
	mustPlugin(t, ann.h.configure(osc, &on, map[string]string{"language": "", "model": pluginModel, "port": strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)}, false))
	local := awaitWorkspace(t, ann.h, func(w Workspace) bool { return len(w.Streams) == 1 }).Streams[0].ID
	ann.give(t, ann.request(t, "鲍勃", "zh", nil), "stream:"+strconv.FormatUint(local, 10))
	bindPlugin(t, ann.h, osc, local)
	mirror := selectDisplay(t, ann.h, local)
	write := func(text string) {
		t.Helper()
		pluginEvent(t, ann.h, book, map[string]string{"write": text})
		awaitWorkspace(t, ann.h, func(Workspace) bool { return mirror.has(text) })
	}
	public := func(want string) {
		t.Helper()
		b := make([]byte, 4096)
		udp.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := udp.Read(b)
		mustPlugin(t, err)
		if !bytes.HasPrefix(b[:n], []byte("/chatbox/input")) || !bytes.Contains(b[:n], []byte(want)) {
			t.Fatalf("错误的公开消息 %q", b[:n])
		}
	}
	mustPlugin(t, ann.h.pause(true))
	write("不发送")
	mustPlugin(t, ann.h.pause(false))
	write("公开和私人")
	public("公开和私人")
	screen := bob.hears(t, "安", "zh")
	awaitWorkspace(t, bob.h, func(Workspace) bool { return screen.has("公开和私人") })
	mustPlugin(t, ann.h.pause(true))
	write("只在本机")
	mustPlugin(t, ann.h.pause(false))
	enabledPlugin(t, ann.h, osc, false)
	write("恢复")
	awaitWorkspace(t, bob.h, func(Workspace) bool { return screen.has("恢复") })
	if screen.has("不发送") || screen.has("只在本机") || len(screen.lines()) != 2 {
		t.Fatalf("暂停时的内容被补发 %+v", screen.lines())
	}
}

// 服务替成员翻译时，安在选来源之前就看得到原声交给谁、谁付费。
func TestLinkServiceTranslates(t *testing.T) {
	noPortal(t)
	s := newLinkService(t)
	service, _ := newCore(t)
	defer service.Close()
	useModels(t, service, liveModels("live"))
	var err error
	s.hub.Processor, err = serverside.New(service.tenant, serverside.Policy{Service: []string{"live"}, MaxConcurrent: 1, MaxCalls: 1, MaxSessionSeconds: 30, MaxAudioSeconds: 30}, nil)
	mustPlugin(t, err)
	s.hub.Allow = func(exchange.Ask) (exchange.Access, bool) {
		return exchange.Access{Process: &exchange.Process{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}}, true
	}
	ann, bob, carl := s.user("安", "zh"), s.user("鲍勃", "en"), s.user("卡尔", "en")
	before := listenTestCalls.Load()
	for _, who := range []string{"鲍勃", "卡尔"} {
		r := ann.request(t, who, "", nil)
		if r.Port.Kind != "voice" || r.Rate != 16000 || !strings.Contains(r.Target, "live") || !strings.Contains(r.Target, "服务付费") {
			t.Fatalf("缺少原声或费用提示 %+v", r)
		}
		ann.give(t, r, "microphone")
	}
	b, c := bob.hears(t, "安", "en"), carl.hears(t, "安", "en")
	ann.mic.put([]byte{1, 2})
	awaitWorkspace(t, bob.h, func(Workspace) bool { return b.has("下一句") })
	awaitWorkspace(t, carl.h, func(Workspace) bool { return c.has("下一句") })
	if listenTestCalls.Load() != before+1 || len(ann.tenant.Sessions()) != 0 {
		t.Fatal("没有共用服务的一次调用，或本机也翻了")
	}
	enabledPlugin(t, bob.h, linkID, false)
	enabledPlugin(t, carl.h, linkID, false)
	awaitWorkspace(t, ann.h, func(w Workspace) bool {
		return len(service.tenant.Sessions()) == 0 && len(w.Streams) == 0 && !ann.mic.on.Load()
	})
}

// 不在名单里时说明原因并给出设备编号，加进去以后自己连上。要收什么由收的人自己选。
func TestLinkAdmission(t *testing.T) {
	noPortal(t)
	s := newLinkService(t)
	ann := s.user("", "zh")
	p := ann.panel(t, func(p linkPanel) bool { return p.Message != "" })
	if p.Phase != "connecting" || p.Device != ann.id.ID() || !strings.Contains(p.Message, "没有让这台设备进入") {
		t.Fatalf("%+v", p)
	}
	s.admit(ann.id, "安")
	bob := s.user("鲍勃", "")
	ann.panel(t, func(p linkPanel) bool { return p.Phase == "connected" && len(p.People) == 1 })
	bob.panel(t, func(p linkPanel) bool { return strings.Contains(p.Message, "我的语言") })
	pluginEvent(t, bob.h, linkID, map[string]any{"receive": []string{"voice", "text"}})
	awaitWorkspace(t, ann.h, func(w Workspace) bool {
		kinds := map[string]bool{}
		for _, r := range getPlugin(w, linkID).Requests {
			kinds[r.Port.Kind] = true
		}
		return len(kinds) == 2 && kinds["voice"] && kinds["text"]
	})
	for _, r := range getPlugin(ann.h.snapshot(), linkID).Requests {
		if r.Port.Kind == "voice" {
			ann.give(t, r, "microphone")
		}
	}
	ann.mic.put([]byte{1, 2})
	w := awaitWorkspace(t, bob.h, func(w Workspace) bool { return len(w.Streams) == 1 })
	if w.Streams[0].Kind != "voice" || w.Streams[0].Rate != 16000 {
		t.Fatalf("原声不对 %+v", w.Streams[0])
	}
	pluginEvent(t, bob.h, linkID, map[string]any{"receive": []string{}})
	awaitWorkspace(t, ann.h, func(w Workspace) bool { return len(getPlugin(w, linkID).Requests) == 0 && !ann.mic.on.Load() })
}
