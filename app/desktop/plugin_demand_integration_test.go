//go:build linux

package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

type demandFixture struct {
	core    *Core
	id      string
	changed chan struct{}
}

// 只有插件知道 open 用的编号。宿主按轨道选择原声，视图只回报进程实际收到的消息。
func startDemandPlugin(t *testing.T) demandFixture {
	t.Helper()
	const manifest = `{
		"version":1, "id":"test.demand", "name":"字幕需求", "entry":"demand.py",
		"inputs":[{"id":"audio","name":"原声","kind":"voice","rate":16000,"received":true}],
		"outputs":[
			{"id":"read","name":"中文译文","kind":"captions","language":"zh","scope":"private"},
			{"id":"other","name":"其他译文","kind":"captions","scope":"private"},
            {"id":"personal","name":"给自己看","kind":"captions","scope":"local"}
		],
		"views":[{"id":"log","name":"收件记录"}]
	}`
	const script = `#!/usr/bin/env python3
import json, sys

def send(op, **fields):
    print(json.dumps(dict(op=op, **fields)), flush=True)

tracks = {"left": 701, "right": 902}
received = []
for raw in sys.stdin:
    msg = json.loads(raw)
    if msg["op"] == "start":
        send("ready")
        for track, serial in tracks.items():
            timing = {"elapsed":{"First":{"Duration":35000000, "Basis":"estimated"}}} if track == "left" else {}
            send("open", port="audio", id=track, track=track, stream=serial, **timing)
        send("subscribe", id="read", stream=tracks["left"])
    elif msg["op"] == "event":
        event = msg["value"]
        if event == "change":
            send("subscribe", id="read", port="other", language="en")
        elif event == "personal":
            send("subscribe", id="read", port="personal", usePersonalLanguage=True, stream=tracks["left"])
        elif event == "conflict":
            send("subscribe", id="read", usePersonalLanguage=True)
        elif event == "withdraw":
            send("unsubscribe", id="read")
        elif event == "authorize":
            send("subscribe", id="read", language="zh", stream=tracks["left"], profiles=["live"])
        elif event == "rate":
            send("open", port="audio", id="bad", stream=903, rate=48000)
        elif event == "timing":
            send("open", port="audio", id="bad", stream=903, elapsed={"First":{"Duration":-1,"Basis":"measured"}})
        elif event == "unopened":
            send("subscribe", id="read", language="zh", stream=903)
        else:
            send("data", id=event, stream=tracks[event], value="AQI=")
    else:
        received.append(msg)
        send("view", id="log", value=received)
`
	dir := t.TempDir()
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0600))
	mustPlugin(t, os.WriteFile(filepath.Join(dir, "demand.py"), []byte(script), 0700))

	c, _ := newCore(t)
	t.Cleanup(c.Close)
	mustPlugin(t, c.tenant.Replace(map[string]engine.Profile{"live": {Driver: "desktop-listening-test"}}))
	h := c.plugins
	changed := make(chan struct{}, 1)
	c.OnEvent(func(name string, _ any) {
		if name == "workspace" {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	})
	h.start()
	id := installExample(t, h, dir)
	enabledPlugin(t, h, id, true)
	return demandFixture{c, id, changed}
}

func (d demandFixture) wait(t *testing.T, check func(PluginState) bool) PluginState {
	t.Helper()
	for timeout := time.After(5 * time.Second); ; {
		p := getPlugin(d.core.plugins.snapshot(), d.id)
		if check(p) {
			return p
		}
		if !p.Running {
			t.Fatalf("插件意外停止 %s", p.Problem)
		}
		select {
		case <-d.changed:
		case <-timeout:
			t.Fatalf("等待插件超时 %+v", p)
		}
	}
}

func TestPluginDemandRejectsInvalidSubscribe(t *testing.T) {
	for _, event := range []string{"authorize", "unopened", "rate", "timing", "conflict"} {
		t.Run(event, func(t *testing.T) {
			before := listenTestCalls.Load()
			d := startDemandPlugin(t)
			d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 })
			pluginEvent(t, d.core.plugins, d.id, event)
			p := d.wait(t, func(p PluginState) bool { return !p.Running })
			if p.Problem == "" || len(d.core.plugins.snapshot().Streams) != 0 ||
				listenTestCalls.Load() != before || len(d.core.tenant.Sessions()) != 0 {
				t.Fatalf("未拒绝越权订阅或残留处理 %+v", p)
			}
		})
	}
}

func TestPluginDemandIntegration(t *testing.T) {
	before := listenTestCalls.Load()
	d := startDemandPlugin(t)
	c, h, id := d.core, d.core.plugins, d.id
	p := d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 })
	ref := p.Views[0].ViewRef
	var consumed int
	receive := func(op string) plugin.Message {
		t.Helper()
		var log []plugin.Message
		d.wait(t, func(PluginState) bool {
			data, err := h.viewData(ref)
			mustPlugin(t, err)
			if len(data.Value) > 0 {
				mustPlugin(t, json.Unmarshal(data.Value, &log))
			}
			return len(log) > consumed
		})
		m := log[consumed]
		consumed++
		if m.Op != op {
			t.Fatalf("进程第 %d 条消息应为 %s，收到 %+v", consumed, op, m)
		}
		return m
	}
	inputs := h.snapshot().Streams
	tracks := map[string]uint64{}
	for _, s := range inputs {
		if s.Provider == id && s.Kind == "voice" {
			tracks[s.Track] = s.ID
		}
	}
	left, right := tracks["left"], tracks["right"]
	req := p.Requests[0]
	if left == 0 || right == 0 || left == right || req.Input != left || req.Stream != 0 ||
		req.Port.Kind != "captions" || req.Language != "zh" {
		t.Fatalf("原声或初始字幕需求错误 %v %+v", tracks, req)
	}
	bind := func(r RequestInfo, input uint64, profiles ...string) (Workspace, error) {
		t.Helper()
		args := map[string]any{"id": id, "port": r.Port.ID, "revision": r.Revision, "stream": input}
		if profiles != nil {
			args["profiles"] = profiles
		}
		raw, err := json.Marshal(args)
		mustPlugin(t, err)
		result, err := c.Call("bindOutput", raw)
		if err != nil {
			return Workspace{}, err
		}
		return result.(Workspace), nil
	}
	approve := func(r RequestInfo, input uint64) (RequestInfo, *engine.Session) {
		t.Helper()
		w, err := bind(r, input, "live")
		mustPlugin(t, err)
		bound := getPlugin(w, id).Requests[0]
		sessions := c.tenant.Sessions()
		if bound.Input != input || bound.Stream == 0 || bound.Stream == input || len(sessions) != 1 || sessions[0].Profile != "live" {
			t.Fatalf("原声与处理结果或会话不符 %+v %+v", bound, sessions)
		}
		session, ok := c.tenant.Session(sessions[0].ID)
		if !ok {
			t.Fatal("模型会话提前结束")
		}
		return bound, session
	}
	released := func(s *engine.Session, remaining []StreamInfo) {
		t.Helper()
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("撤销后模型仍在运行")
		}
		if w := h.snapshot(); len(c.tenant.Sessions()) != 0 || !slices.Equal(w.Streams, remaining) {
			t.Fatalf("未回收处理或误关原声 %+v", w.Streams)
		}
	}
	pause := func(on bool) {
		t.Helper()
		raw, err := json.Marshal(map[string]bool{"paused": on})
		mustPlugin(t, err)
		_, err = c.Call("pauseSending", raw)
		mustPlugin(t, err)
		if receive("pause").Paused != on {
			t.Fatalf("进程的暂停状态应为 %v", on)
		}
	}

	b := outputBinding{ID: id, Port: req.Port.ID, Revision: req.Revision, Stream: left, Profiles: []string{"unconfigured", "live"}}
	preview := previewBinding(t, c, b)
	if preview.Index != 0 || len(preview.Unavailable) != 1 || preview.Unavailable[0].Profile != "unconfigured" || preview.Unavailable[0].Problem == "" ||
		len(preview.Paths) != 1 || len(preview.Paths[0].Steps) != 1 ||
		preview.Paths[0].Steps[0].Profile != "live" || preview.Paths[0].Steps[0].Payment != "own" || preview.Paths[0].Steps[0].Input.Rate != 16000 ||
		preview.Elapsed.First.Duration != 35*time.Millisecond || preview.Elapsed.First.Basis != "estimated" || preview.Paths[0].Timing.First.Known() {
		t.Fatalf("预检丢失了模型、端口格式或前段耗时 %+v", preview)
	}
	b.Stream = right
	if _, err := c.planOutput(b); err == nil {
		t.Fatal("预检绕过了本次订阅的输入限定")
	}
	if _, err := bind(req, left); err == nil {
		t.Fatal("选择原声就取得了模型权限")
	}
	if _, err := bind(req, right, "live"); err == nil {
		t.Fatal("绑定了订阅指定之外的输入")
	}
	if listenTestCalls.Load() != before || len(c.tenant.Sessions()) != 0 {
		t.Fatal("未获准就调用了模型")
	}
	first, session := approve(req, left)
	if first.Reason != preview.Reason {
		t.Fatalf("预检与实际处理不符 %s %s", first.Reason, preview.Reason)
	}
	// 模拟模型每帧复用字幕 ID。用本机视图确认暂停期间确实产生了定稿，
	// 再恢复外发并检查进程的收件记录。下一份需求使用新的字幕流。
	display := selectDisplay(t, h, first.Stream)
	pause(true)
	pluginEvent(t, h, id, "left")
	d.wait(t, func(PluginState) bool { return display.has("下一句") })
	pause(false)
	if getPlugin(h.snapshot(), id).Requests[0].Stream != first.Stream {
		t.Fatal("恢复后未保留原绑定")
	}
	pluginEvent(t, h, id, "change")
	p = d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 && p.Requests[0].Language == "en" })
	released(session, inputs)
	if m := receive("end"); m.Stream != first.Stream || m.ID != first.Port.ID {
		t.Fatalf("更新订阅未结束旧结果 %+v", m)
	}
	next := p.Requests[0]
	if next.Stream != 0 || next.Input != 0 || next.Revision == first.Revision {
		t.Fatalf("更新需求沿用了旧授权 %+v", next)
	}
	if _, err := bind(first, left, "live"); err == nil {
		t.Fatal("旧版本仍能授权")
	}

	// 新订阅省略 stream，由宿主选择另一路原声。恢复后同一绑定应能交付新内容。
	b.Revision = next.Revision
	if p := previewBinding(t, c, b); p.Elapsed.First.Known() {
		t.Fatal("左右两路输入共用了时间", p)
	}
	second, session := approve(next, right)
	pause(true)
	pause(false)
	pluginEvent(t, h, id, "right")
	for _, want := range []contract.Caption{
		{ID: "1", Role: contract.CaptionTarget, Text: "预"},
		{ID: "1", Role: contract.CaptionTarget, Text: "预览"},
		{ID: "1", Role: contract.CaptionTarget, Text: "定稿", Final: true},
		{ID: "2", Role: contract.CaptionTarget, Text: "下一句", Final: true},
	} {
		m := receive("deliver")
		var line contract.Caption
		mustPlugin(t, json.Unmarshal(m.Value, &line))
		if m.ID != next.Port.ID || m.Stream != second.Stream || m.Language != "en" || line != want {
			t.Fatalf("译文交付错误 %+v %+v，期望 %+v", m, line, want)
		}
	}
	// 宿主只撤销授权时，需求仍在，重新选择原声仍需明确许可。
	w, err := bind(second, 0)
	mustPlugin(t, err)
	released(session, inputs)
	pending := getPlugin(w, id).Requests[0]
	if receive("end").Stream != second.Stream || pending.Stream != 0 || pending.Input != 0 || pending.Revision == second.Revision {
		t.Fatalf("宿主撤销后仍有旧绑定 %+v", pending)
	}
	if _, err := bind(pending, right); err == nil {
		t.Fatal("重新绑定沿用了已撤销的模型权限")
	}
	third, session := approve(pending, right)
	pluginEvent(t, h, id, "withdraw")
	d.wait(t, func(p PluginState) bool { return len(p.Requests) == 0 })
	released(session, inputs)
	if m := receive("end"); m.Stream != third.Stream {
		t.Fatalf("插件撤回后没有正确结束交付 %+v", m)
	}
	pluginEvent(t, h, id, "change")
	p = d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 })
	_, session = approve(p.Requests[0], right)
	enabledPlugin(t, h, id, false)
	released(session, nil)
}

// 用独立插件验证从请求个人语种到宿主预检、授权、复用与释放的全过程。
func TestPersonalLanguageSubscription(t *testing.T) {
	d := startDemandPlugin(t)
	c, h := d.core, d.core.plugins
	p := d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 })
	fixed := p.Requests[0]
	set := func(language string) RequestInfo {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"language": language})
		mustPlugin(t, err)
		w, err := c.Call("setPersonalLanguage", raw)
		mustPlugin(t, err)
		return getPlugin(w.(Workspace), d.id).Requests[0]
	}
	if after := set("en"); after.Language != "zh" || after.Revision != fixed.Revision {
		t.Fatal("改动了固定语种需求", after)
	}
	set("")
	pluginEvent(t, h, d.id, "personal")
	p = d.wait(t, func(p PluginState) bool { return len(p.Requests) == 1 && p.Requests[0].UsePersonalLanguage })
	req := p.Requests[0]
	b := outputBinding{ID: d.id, Port: req.Port.ID, Revision: req.Revision, Stream: req.Input, Profiles: []string{"live"}}
	if err := c.bindOutput(b); err != errNoPersonalLanguage {
		t.Fatalf("未设置时错误为 %v", err)
	}
	en := set(" EN ")
	if en.Language != "en" || en.Revision == req.Revision || en.Input != req.Input || en.Stream != 0 {
		t.Fatal(en)
	}
	b.Revision = en.Revision
	if p := previewBinding(t, c, b); p.Index < 0 || p.Paths[p.Index].Steps[0].Output.Language != "en" {
		t.Fatal(p)
	}
	zh := set("zh")
	if err := c.bindOutput(b); err == nil || len(c.tenant.Sessions()) != 0 {
		t.Fatal("旧版本启动了另一种处理")
	}
	b.Revision = zh.Revision
	mustPlugin(t, c.bindOutput(b))
	bound := getPlugin(h.snapshot(), d.id).Requests[0]
	if bound.Stream == 0 || bound.Language != "zh" {
		t.Fatal(bound)
	}
	state, err := c.requestListening(ListenOptions{Profile: "live", Stream: req.Input, UsePersonalLanguage: true})
	mustPlugin(t, err)
	if state.Output != bound.Stream || state.Options.Language != "zh" || len(c.tenant.Sessions()) != 1 {
		t.Fatal("两个入口没有复用同一语种的获准处理", state)
	}
	after := set("en")
	if after.Stream != bound.Stream || after.Revision != bound.Revision || after.Language != "zh" {
		t.Fatal("已有处理应继续使用原授权", after)
	}
	mustPlugin(t, c.bindOutput(outputBinding{ID: d.id, Port: req.Port.ID, Revision: after.Revision}))
	free := getPlugin(h.snapshot(), d.id).Requests[0]
	if free.Stream != 0 || free.Language != "en" || free.Revision == after.Revision {
		t.Fatal(free)
	}
	_, err = c.listeningState(state.ID, true)
	mustPlugin(t, err)
	if len(c.tenant.Sessions()) != 0 {
		t.Fatal("会话未释放")
	}
}
