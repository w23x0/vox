//go:build linux

package desktop

import (
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/engine"
)

// 麦克风和游戏声音都是假的，开关次数由测试核对。
type routeDevice struct {
	testSource
	mic atomic.Bool
}

func (d *routeDevice) Record(_ string, _ int, put func([]byte)) (func() error, error) {
	if d.mic.Swap(true) {
		return nil, errors.New("麦克风重复打开")
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
				put([]byte{1, 2})
			}
		}
	}()
	return func() error { close(done); d.mic.Store(false); return nil }, nil
}

// 用户只选来源。麦克风、抓音和翻译由宿主接好，没人用了自动关，窗口开没开都一样。
func TestRouteOwnsDevices(t *testing.T) {
	noPortal(t)
	c, _ := newCore(t)
	defer c.Close()
	device := &routeDevice{}
	c.recorder = device
	mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
	b := *c.current()
	spec := listenTestModel{}.Spec()
	m, ok := translationModel("live", "测试模型", "", &spec)
	if !ok {
		t.Fatal("测试模型不能翻译")
	}
	b.translations = []TranslationModel{m}
	c.built.Store(&b)
	c.Start()
	h := c.plugins

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	mustPlugin(t, err)
	defer udp.Close()
	chat, book := installExample(t, h, "osc"), installExample(t, h, "notebook")
	on := true
	port := strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)
	mustPlugin(t, h.configure(chat, &on, map[string]string{"language": "en", "port": port}, false))
	enabledPlugin(t, h, book, true)
	request := func(id string) RequestInfo {
		t.Helper()
		w := awaitWorkspace(t, h, func(w Workspace) bool { return len(getPlugin(w, id).Requests) == 1 })
		return getPlugin(w, id).Requests[0]
	}
	route := func(id, source string) error {
		t.Helper()
		r := request(id)
		raw, _ := json.Marshal(map[string]any{"id": id, "port": r.Port.ID, "revision": r.Revision, "source": source})
		_, err := c.Call("setRoute", raw)
		return err
	}
	off := func(what string) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); device.mic.Load() || len(c.tenant.Sessions()) > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what, "：麦克风", device.mic.Load(), "模型", len(c.tenant.Sessions()))
			}
		}
	}

	// 麦克风翻成英文发到聊天框，选择会留在状态里。
	mustPlugin(t, route(chat, "microphone"))
	if r := request(chat); r.Source != "microphone" || r.Profile != "live" || !device.mic.Load() {
		t.Fatalf("没有接上麦克风 %+v", r)
	}
	packet := make([]byte, 1024)
	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, _, err := udp.ReadFrom(packet); err != nil || !strings.Contains(string(packet[:n]), "/chatbox/input") {
		t.Fatal("聊天框没有收到译文", err)
	}
	mustPlugin(t, route(chat, ""))
	off("停止后没有关麦")

	// 插件自己停掉时没有人按停止，麦克风也要关。
	mustPlugin(t, route(chat, "microphone"))
	enabledPlugin(t, h, chat, false)
	off("插件停用后没有关麦")

	// 便笺没有指定语种，按个人语言翻译程序的声音。
	if route(book, "program:game") == nil {
		t.Fatal("没有目标语种也开始翻译")
	}
	off("失败后有遗留")
	mustPlugin(t, h.setPersonalLanguage("zh"))
	mustPlugin(t, route(book, "program:game"))
	awaitWorkspace(t, h, func(w Workspace) bool { return len(readBook(h, w, book)) == 2 })
	if r := request(book); r.Source != "program:game" || device.mic.Load() {
		t.Fatalf("程序声音不该打开麦克风 %+v", r)
	}
	mustPlugin(t, route(book, "microphone"))
	if !device.mic.Load() {
		t.Fatal("换成麦克风没有接上")
	}
	mustPlugin(t, route(book, ""))
	off("换过来源后有遗留")

	// 用户用命令单独打开的麦克风不归这里关。
	mustPlugin(t, c.setCollaborationMic(true))
	mustPlugin(t, route(book, "microphone"))
	mustPlugin(t, route(book, ""))
	time.Sleep(50 * time.Millisecond)
	if !device.mic.Load() {
		t.Fatal("关掉了用户单独打开的麦克风")
	}
	for _, bad := range []string{"camera", "program:", "stream:x", "stream:999"} {
		if route(book, bad) == nil {
			t.Fatal("接受了无效来源", bad)
		}
	}
}
