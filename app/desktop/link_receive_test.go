//go:build linux

package desktop

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestLinkReceiveCompare(t *testing.T) {
	const link = "vox.link"
	pkg := linkPackage(t)
	sid, err := stream.NewIdentity()
	mustPlugin(t, err)
	node := &nodegw.Server{Identity: sid}
	relay := &flowgw.Server{Relay: true, Check: node.Check}
	node.Session, node.Flow = relay.ServeSession, relay.ServeFlow
	server := httptest.NewServer(nodegw.Handler(node))
	t.Cleanup(server.Close)

	type side struct {
		*linkUser
		input *liveStream
		read  imageReader
	}
	connect := func(t *testing.T, u, peer *side, permit flowgw.Permit) {
		t.Helper()
		expiry := time.Now().Add(10 * time.Minute)
		m, err := (flowgw.Membership{Session: permit.Topic.Source.Session, Peers: []string{peer.id.ID()}}).Issue(sid, u.id.ID(), expiry)
		mustPlugin(t, err)
		p, err := permit.Issue(sid, u.id.ID(), expiry)
		mustPlugin(t, err)
		session := filepath.Join(u.root, "room.session")
		mustPlugin(t, os.WriteFile(session, []byte(m.String()), 0600))
		mustPlugin(t, os.WriteFile(filepath.Join(u.root, "room.flow"), []byte(p.String()), 0600))
		id := installExample(t, u.h, pkg)
		settings := getPlugin(u.h.snapshot(), id).Settings
		settings["url"], settings["identity"] = "ws"+strings.TrimPrefix(server.URL, "http"), filepath.Join(u.root, "identity")
		settings["session"], settings["flows"] = session, u.root
		action := "connect"
		if len(permit.Audience) == 0 {
			action = "connectWithLocal"
			// 只在临时安装目录记录真实进程的标准输入，插件忽略的正文也能查到。
			entry := filepath.Join(u.h.dir(id), "voxlink")
			mustPlugin(t, os.Rename(entry, entry+".real"))
			mustPlugin(t, os.WriteFile(entry, []byte("#!/bin/sh\ntee stdin.jsonl | ./voxlink.real\n"), 0700))
		}
		on := true
		mustPlugin(t, u.h.configure(id, &on, settings, false))
		ref := testView(t, u.h, id)
		pluginEvent(t, u.h, id, action)
		awaitWorkspace(t, u.h, func(Workspace) bool {
			d, _ := u.h.viewData(ref)
			var panel struct{ Phase string }
			return json.Unmarshal(d.Value, &panel) == nil && panel.Phase == "connected"
		})
	}

	for _, tc := range []struct {
		name                 string
		publishMS, receiveMS int
		textStream           bool
	}{
		{"receiver", 10000, 10, false},
		{"publisher", 10, 10000, false},
		{"receiver against existing stream", 10000, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := &side{linkUser: newLinkUser(t)}, &side{linkUser: newLinkUser(t)}
			sides := []*side{a, b}
			src := routing.Source{Session: "room", Origin: a.id.ID(), Speaker: "alice", Track: "page", Utterance: "one"}
			if tc.textStream {
				src.Utterance = ""
			}
			topic := flowgw.Topic{Source: src, Info: routing.Info{Kind: routing.Text, Language: "zh"}}
			// 发布方也可以直接提供同源文字流。此时输入耗时已经包含读图。
			for _, u := range sides {
				info := StreamInfo{Kind: "image", Session: src.Session, Source: src.Origin}
				ms := 3
				if tc.textStream && u == a {
					info.Kind, info.Language = "text", "zh"
					ms += tc.publishMS
				}
				u.h.mu.Lock()
				u.input = u.h.openStream(info, src)
				u.input.prior = &timing.Sample{At: time.Now(), Elapsed: routing.Timing{First: timingMS(ms), Final: timingMS(ms)}}
				u.h.mu.Unlock()
			}
			connect(t, a, b, flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{b.id.ID()}})
			connect(t, b, a, flowgw.Permit{Topic: topic, Channel: "down"})
			if len(getPlugin(a.h.snapshot(), link).Requests) != 0 {
				t.Fatal("接收端选择同源输入前就向发布端发起了请求")
			}
			approve := func(u *side, ms int) RequestInfo {
				t.Helper()
				w := awaitWorkspace(t, u.h, func(w Workspace) bool { return len(getPlugin(w, link).Requests) == 1 })
				r := getPlugin(w, link).Requests[0]
				if r.LocalOnly != (u == b) || r.Pending || r.Input != 0 || r.Stream != 0 || len(w.Streams) != 1 {
					t.Fatalf("待授权请求不符 %+v", r)
				}
				if u.input.Kind == "text" {
					mustPlugin(t, u.h.bind(link, r.Port.ID, r.Revision, u.input.ID))
					return r
				}
				if u == b && u.h.bind(link, r.Port.ID, r.Revision, u.input.ID) == nil {
					t.Fatal("只选图片就取得了读图权限")
				}
				tr := u.read.transform()
				tr.model.Elapsed = routing.Timing{First: timingMS(ms), Final: timingMS(ms)}
				mustPlugin(t, u.h.bind(link, r.Port.ID, r.Revision, u.input.ID, tr))
				return r
			}
			down := approve(b, tc.receiveMS)
			pending := getPlugin(b.h.snapshot(), link).Requests
			if len(pending) != 1 || !pending[0].Pending || pending[0].Input != b.input.ID || pending[0].Stream != 0 || b.read.opened.Load() != 0 {
				t.Fatalf("发布端授权前接收端应等待协商 %+v", pending)
			}
			approve(a, tc.publishMS)

			local := tc.receiveMS < tc.publishMS
			winner, loser := a, b
			if local {
				winner, loser = b, a
			}
			bound := awaitLinkBinding(t, winner.h)
			awaitWorkspace(t, loser.h, func(w Workspace) bool { return len(getPlugin(w, link).Requests) == 0 })
			w := awaitWorkspace(t, b.h, func(w Workspace) bool { return len(w.Streams) == 2 })
			out := w.Streams[1]
			if bound.Input != winner.input.ID || bound.LocalOnly != local || out.Received == local || out.Kind != "text" ||
				local && (bound.Port.ID != down.Port.ID || bound.Stream != out.ID) {
				t.Fatalf("获选的绑定与接收端结果不符 %+v %+v", bound, out)
			}

			reader := func() *process {
				b.h.mu.Lock()
				defer b.h.mu.Unlock()
				return textReceiver(t, b.h, "reader", plugin.Local)
			}()
			bindPlugin(t, b.h, "reader", out.ID)
			const text = "图中的文字"
			for _, u := range sides {
				frame := contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte(text)}
				if u.input.Kind == "text" {
					frame = contract.Text("未获选的远端结果")
				}
				u.h.mu.Lock()
				u.h.publish(u.input, frame)
				u.h.mu.Unlock()
			}
			select {
			case d := <-reader.out:
				if d.msg.Op != "deliver" || d.msg.Stream != out.ID || string(d.msg.Value) != `"`+text+`"` {
					t.Fatalf("本机读到错误的结果 %+v", d.msg)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("本机未读到文字")
			}

			// disconnect 与正文走同一条管道。等它生效后检查此前所有交付。
			pluginEvent(t, b.h, link, "disconnect")
			for _, u := range sides {
				awaitWorkspace(t, u.h, func(w Workspace) bool {
					p := getPlugin(w, link)
					return p.Running && len(p.Requests) == 0 && len(w.Streams) == 1 && w.Streams[0].ID == u.input.ID &&
						u.read.opened.Load() == u.read.closed.Load()
				})
			}
			if winner.read.opened.Load() != 1 || loser.read.opened.Load() != 0 {
				t.Fatalf("处理启动次数不符，发布端 %d，接收端 %d", a.read.opened.Load(), b.read.opened.Load())
			}
			awaitWorkspace(t, b.h, func(Workspace) bool {
				log, err := os.ReadFile(filepath.Join(b.h.dir(link), "stdin.jsonl"))
				mustPlugin(t, err)
				if bytes.Count(log, []byte(`"candidates"`)) != 1 || bytes.Contains(log, []byte(`"deliver"`)) || bytes.Contains(log, []byte(text)) {
					t.Fatalf("接收插件未按预期参与一次协商或收到了正文 %s", log)
				}
				return bytes.Contains(log, []byte(`"disconnect"`))
			})
		})
	}
}
