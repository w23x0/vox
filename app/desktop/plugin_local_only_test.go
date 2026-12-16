package desktop

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

func TestLocalOnlyRequiresExactSource(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	c := &Core{plugins: h}
	r := textReceiver(t, h, "broker", plugin.Private)
	msg := plugin.Message{Op: "subscribe", Port: "read", ID: "local", LocalOnly: true, Negotiation: "n",
		Session: "room", Source: "origin", Track: "track", Speaker: "speaker", Utterance: "sentence"}
	for _, change := range []func(*plugin.Message){
		func(m *plugin.Message) { m.Negotiation = "" },
		func(m *plugin.Message) { m.Negotiation = "bad id" },
		func(m *plugin.Message) { m.Session = "" },
		func(m *plugin.Message) { m.Source = " " },
		func(m *plugin.Message) { m.Track = "" },
		func(m *plugin.Message) { m.Speaker = "\n" },
		func(m *plugin.Message) { m.Utterance = strings.Repeat("a", 161) },
	} {
		bad := msg
		change(&bad)
		if h.receive(r, bad) == nil || r.requests[msg.ID] != nil {
			t.Fatalf("接受了无效订阅 %+v", bad)
		}
	}
	if err := h.receive(r, msg); err != nil {
		t.Fatal(err)
	}
	p := h.snapshot().Plugins[0]
	req, ordinary := p.Requests[0], p.Requests[1]
	if !req.LocalOnly || req.Port.Scope != plugin.Local || req.Session != msg.Session || req.Source != msg.Source ||
		req.Track != msg.Track || req.Speaker != msg.Speaker || req.Utterance != msg.Utterance ||
		ordinary.LocalOnly || ordinary.Port.Scope != plugin.Private || p.Manifest.Outputs[0].Scope != plugin.Private {
		t.Fatal(p)
	}

	// 已有完全匹配的流，也不能替换用户选中的另一路。显示用的元数据不能作为匹配依据。
	src := routing.Source{Session: "room", Origin: "origin", Track: "track", Speaker: "speaker", Utterance: "sentence"}
	good := h.openStream(StreamInfo{Kind: "text", Language: "zh", Session: "room", Source: "origin"}, src)
	b := outputBinding{ID: "broker", Port: msg.ID, Revision: req.Revision}
	for _, change := range []func(*routing.Source){
		func(s *routing.Source) { s.Session = "other" },
		func(s *routing.Source) { s.Origin = "other" },
		func(s *routing.Source) { s.Track = "other" },
		func(s *routing.Source) { s.Speaker = "" },
		func(s *routing.Source) { s.Utterance = "other" },
	} {
		wrong := src
		change(&wrong)
		b.Stream = h.openStream(good.StreamInfo, wrong).ID
		if _, err := c.planOutput(b); err == nil || c.bindOutput(b) == nil || len(r.out) != 0 || r.requests[msg.ID].pending != nil {
			t.Fatalf("错误来源进入预检或协商 %+v", wrong)
		}
	}
	b.Stream = good.ID
	if plan, err := c.planOutput(b); err != nil || !plan.NeedsNegotiation || plan.Index != 0 || len(r.out) != 0 {
		t.Fatal(plan, err)
	}
	if err := c.bindOutput(b); err != nil {
		t.Fatal(err)
	}
	stale := localActivation(t, r, 0)
	h.closeStream(good)
	if len(r.out) != 1 || (<-r.out).msg.Op != "end" {
		t.Fatal("来源关闭没有撤回候选")
	}
	b.Stream = h.openStream(good.StreamInfo, src).ID
	if err := h.receive(r, stale); err != nil || c.bindOutput(b) == nil || len(r.out) != 0 || r.requests[msg.ID].stream != 0 {
		t.Fatal("重开同源输入沿用了旧授权", err)
	}
	msg.Speaker, msg.Utterance = "", ""
	if err := h.receive(r, msg); err != nil {
		t.Fatal(err)
	}
	b.Revision = r.requests[msg.ID].revision
	if _, err := c.planOutput(b); err == nil || c.bindOutput(b) == nil || len(r.out) != 0 {
		t.Fatal("把未填写的说话人和发言当作通配符")
	}
}

func localActivation(t *testing.T, r *process, options int) plugin.Message {
	t.Helper()
	if len(r.out) != 1 {
		t.Fatalf("只应收到一条候选消息，实际 %d 条", len(r.out))
	}
	m := (<-r.out).msg
	var offer plugin.Candidates
	if m.Op != "candidates" || m.Stream != 0 || plugin.Decode(m.Value, &offer) != nil ||
		offer.Input == "" || len(offer.Options) != options || bytes.Contains(m.Value, []byte("private-")) {
		t.Fatalf("匿名候选无效 %+v %s", m, m.Value)
	}
	choice := offer.Input
	if options > 0 {
		choice = offer.Options[0].ID
	}
	return plugin.Message{Op: "activate", ID: m.ID, Revision: m.Revision, Choice: choice}
}

func TestLocalOnlyWithholdsCaptionHistoryAndLiveFrames(t *testing.T) {
	h := newPluginHost(t.Context(), t.TempDir(), nil)
	defer h.close()
	r := textReceiver(t, h, "broker", plugin.Local)
	r.p.manifest.Outputs[0].Kind = "captions"
	msg := plugin.Message{Op: "subscribe", ID: "read", LocalOnly: true, Negotiation: "n", Session: "room", Source: "u", Track: "a"}
	if err := h.receive(r, msg); err != nil {
		t.Fatal(err)
	}
	in := h.openStream(StreamInfo{Kind: "captions", Language: "zh"}, routing.Source{Session: "room", Origin: "u", Track: "a"})
	h.publish(in, timingCaption("1", "private-history", true))
	if err := h.bind("broker", msg.ID, r.requests[msg.ID].revision, in.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.receive(r, localActivation(t, r, 0)); err != nil {
		t.Fatal(err)
	}
	h.publish(in, timingCaption("2", "private-live", true))
	if r.requests[msg.ID].stream != in.ID || len(in.lines) != 2 || len(r.out) != 0 {
		t.Fatal("原样结果未保留在本机或插件收到了字幕")
	}
	h.closeStream(in)
	if r.requests[msg.ID].stream != 0 || len(r.out) != 1 || (<-r.out).msg.Op != "end" {
		t.Fatal("来源关闭没有撤销仅本机订阅")
	}
}

func TestLocalOnlyExposesAndReleasesResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active atomic.Int32
		read := testProcessor(routing.Info{Kind: routing.Image}, routing.Info{Kind: routing.Text, Language: "zh"}, 0, &active)
		c, err := New(Options{ConfigDir: t.TempDir(), Processors: map[string]Processor{"private-reader": read}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		h := c.plugins
		r := textReceiver(t, h, "broker", plugin.Private)
		reader := textReceiver(t, h, "reader", plugin.Local)
		in := h.openStream(StreamInfo{Kind: "image", Provider: "private-camera"}, routing.Source{Session: "room", Origin: "u", Track: "a"})
		msg := plugin.Message{Op: "subscribe", ID: "read", LocalOnly: true, Negotiation: "n", Session: "room", Source: "u", Track: "a"}
		if err := h.receive(r, msg); err != nil {
			t.Fatal(err)
		}
		b := outputBinding{ID: "broker", Port: msg.ID, Revision: r.requests[msg.ID].revision, Stream: in.ID, Processors: []string{"private-reader"}}
		if err := c.bindOutput(b); err != nil {
			t.Fatal(err)
		}
		activate := localActivation(t, r, 1)
		synctest.Wait()
		if req := h.snapshot().Plugins[0].Requests[0]; !req.Pending || req.Input != in.ID || req.Stream != 0 || active.Load() != 0 {
			t.Fatal("确认前已启动或丢失候选", req)
		}
		h.mu.Lock()
		err = h.receive(r, activate)
		h.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		w := h.snapshot()
		req := w.Plugins[0].Requests[0]
		if active.Load() != 1 || !req.LocalOnly || req.Pending || len(w.Streams) != 2 || req.Stream != w.Streams[1].ID {
			t.Fatal("工作区缺少获选结果", w)
		}
		if err := h.bind("reader", "read", reader.requests["read"].revision, req.Stream); err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		h.publish(in, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("private-body")})
		h.mu.Unlock()
		synctest.Wait()
		if len(r.out) != 0 || len(reader.out) != 1 || string((<-reader.out).msg.Value) != `"private-body"` {
			t.Fatal("正文只能交付给另行授权的去向")
		}
		h.mu.Lock()
		err = h.receive(r, plugin.Message{Op: "unsubscribe", ID: msg.ID})
		h.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		w = h.snapshot()
		if active.Load() != 0 || len(w.Streams) != 1 || len(w.Plugins[0].Requests) != 0 || w.Plugins[1].Requests[0].Stream != 0 ||
			len(r.out) != 1 || len(reader.out) != 1 || (<-reader.out).msg.Op != "end" {
			t.Fatal("撤订后仍保留处理、结果或下游绑定", w)
		}
		if end := (<-r.out).msg; end.Op != "end" || end.Stream != 0 || end.ID != msg.ID || len(end.Value) != 0 {
			t.Fatal(end)
		}
	})
}
