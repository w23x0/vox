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
	useModels(t, c, liveModels(pluginModel))
	c.Start()
	h := c.plugins

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	mustPlugin(t, err)
	defer udp.Close()
	chat, book := installExample(t, h, "osc"), installExample(t, h, "notebook")
	on := true
	port := strconv.Itoa(udp.LocalAddr().(*net.UDPAddr).Port)
	mustPlugin(t, h.configure(chat, &on, map[string]string{"language": "en", "model": pluginModel, "port": port}, false))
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
	if r := request(chat); r.Source != "microphone" || r.Model != pluginModel || !device.mic.Load() {
		t.Fatalf("没有接上麦克风 %+v", r)
	}
	packet := make([]byte, 1024)
	udp.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, _, err := udp.ReadFrom(packet); err != nil || !strings.Contains(string(packet[:n]), "/chatbox/input") {
		t.Fatal("聊天框没有收到译文", err)
	}

	// 改选项会重启插件，去向没变就接回原来的来源。
	// 连着改两次，中间那次还没接回也不丢。
	for _, lang := range []string{"", "zh"} {
		mustPlugin(t, h.configure(chat, nil, map[string]string{"language": lang, "model": pluginModel, "port": port}, false))
	}
	awaitWorkspace(t, h, func(w Workspace) bool {
		rs := getPlugin(w, chat).Requests
		return len(rs) == 1 && rs[0].Source == "microphone" && rs[0].Language == "zh" && rs[0].Stream != 0
	})
	mustPlugin(t, route(chat, ""))
	off("停止后没有关麦")

	// 已经停掉的来源不会因为改选项又接上。
	mustPlugin(t, h.configure(chat, nil, map[string]string{"language": "en", "model": pluginModel, "port": port}, false))
	if r := request(chat); r.Source != "" || device.mic.Load() {
		t.Fatalf("停掉的来源又接上了 %+v", r)
	}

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
	for _, s := range h.snapshot().Streams {
		if s.Kind == "voice" {
			t.Fatal("程序的原声出现在来源列表里")
		}
	}
	awaitWorkspace(t, h, func(w Workspace) bool { return len(readBook(h, w, book)) == 2 })
	// 界面能看到正在交给插件的内容，不用插件自己有页面。
	content := func(id string) *ViewStream {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"id": id, "port": request(id).Port.ID})
		v, err := c.Call("routeData", raw)
		mustPlugin(t, err)
		return v.(*ViewStream)
	}
	if got := content(book); got == nil || got.Language != "zh" || len(got.Samples) == 0 || request(book).Translate != pluginModel {
		t.Fatalf("看不到交给插件的内容 %+v", got)
	}
	if r := request(book); r.Source != "program:game" || device.mic.Load() {
		t.Fatalf("程序声音不该打开麦克风 %+v", r)
	}
	mustPlugin(t, route(book, "microphone"))
	if !device.mic.Load() {
		t.Fatal("换成麦克风没有接上")
	}
	mustPlugin(t, route(book, ""))
	off("换过来源后有遗留")
	if content(book) != nil {
		t.Fatal("停止后还能看到内容")
	}
	if _, err := c.Call("routeData", json.RawMessage(`{"id":"vox.notebook","port":"none"}`)); err == nil {
		t.Fatal("接受了不存在的需求")
	}

	for _, bad := range []string{"camera", "program:", "stream:x", "stream:999"} {
		if route(book, bad) == nil {
			t.Fatal("接受了无效来源", bad)
		}
	}
}
