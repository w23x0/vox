package pipeline

// 「对配对的节点说话」：两套 Core（app/pairing）在本机回环上互加配对，B 的 speak 流水线当起点、A 当终点看字。
// 声音来自假的插件输入，模型是测试 driver（收到声音就出一句字幕）。只证明流水线这一层的规则自洽：
// 开着本机输出只转字幕、只给配对的节点用时各路自己选走法、移出 / 拒绝时这一路停下。没有真音频、真模型、真网络。

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// captioner 是测试用的 driver：实时翻译、16 kHz PCM16 输入，每收到 10 帧声音出一句定稿字幕「第 n 句」。不模拟任何厂商。
type captioner struct{}

func (captioner) Open(json.RawMessage) (contract.Model, error) { return captioner{}, nil }
func (captioner) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Duplex}, Upstream: "test/captioner",
		AudioIn:       &contract.AudioFormat{Codec: contract.CodecPCM16, Rate: 16000, Channels: 1},
		LiveTranslate: &contract.LiveTranslate{AutoSource: true}}
}
func (captioner) Run(ctx context.Context, c contract.Call) error {
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	n := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.In:
			if !ok {
				return nil
			}
			if f.Kind != contract.KindAudio {
				continue
			}
			if n++; n%10 == 0 {
				b, _ := json.Marshal(contract.Caption{ID: "s" + strconv.Itoa(n/10), Role: "target", Text: "第 " + strconv.Itoa(n/10) + " 句", Final: true})
				if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b}); err != nil {
					return err
				}
			}
		}
	}
}

func init() { contract.Register("pipeline-test-captioner", captioner{}) }

// fakeSource 是假的插件输入：每 20 ms 送一片 16 kHz 静音。
type fakeSource struct{ stop chan struct{} }

func (s *fakeSource) Health() error   { return nil }
func (s *fakeSource) OnHealth(func()) {}
func (s *fakeSource) Close()          { close(s.stop) }

func pluginInput(name string, rate int, onData func([]byte)) (Source, error) {
	s := &fakeSource{stop: make(chan struct{})}
	go func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				onData(make([]byte, rate*2/50))
			}
		}
	}()
	return s, nil
}

type core struct {
	h     *pairing.Host
	id    *stream.Identity
	ten   *engine.Tenant
	talks chan *peergw.Talk
}

func newCore(t *testing.T, name string, profiles map[string]engine.Profile) *core {
	t.Helper()
	id, _ := stream.NewIdentity()
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "local", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	c := &core{id: id, ten: ten, talks: make(chan *peergw.Talk, 8)}
	c.h = pairing.New(pairing.Options{Identity: id, Name: name, Addr: addr,
		Tenant: func() (*engine.Tenant, error) { return ten, nil },
		OnTalk: func(_ pairing.Friend, tk *peergw.Talk) { c.talks <- tk }})
	t.Cleanup(c.h.Close)
	if err := c.h.Configure(pairing.Config{Public: addr}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.h.Hold())
	return c
}

func befriend(t *testing.T, a, b *core) {
	ca, _ := a.h.Code()
	cb, _ := b.h.Code()
	if _, err := a.h.Add(cb, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.h.Add(ca, ""); err != nil {
		t.Fatal(err)
	}
}

// peerStatusLog 收流水线的状态。
type peerStatusLog struct {
	mu   sync.Mutex
	last Status
	ch   chan Status
}

func (l *peerStatusLog) put(s Status) {
	l.mu.Lock()
	l.last = s
	l.mu.Unlock()
	select {
	case l.ch <- s:
	default:
	}
}

func (l *peerStatusLog) wait(t *testing.T, ok func(Status) bool) Status {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		l.mu.Lock()
		s := l.last
		l.mu.Unlock()
		if ok(s) {
			return s
		}
		select {
		case <-l.ch:
		case <-deadline:
			t.Fatalf("status never matched; last %+v", s)
		}
	}
}

func callbacks(b *core, log *peerStatusLog, caps chan Caption) Callbacks {
	return Callbacks{
		Status:      log.put,
		Caption:     func(c Caption) { caps <- c },
		PluginInput: pluginInput,
		TalkTo: func(ctx context.Context, r TalkRequest) (PeerTalk, error) {
			s, err := b.h.Talk(ctx, r.ID, peergw.SpeakOptions{Tenant: b.ten, Relay: r.Relay, Profile: r.Profile, Source: r.Source})
			if err != nil {
				return PeerTalk{}, err
			}
			return PeerTalk{Speaker: s, Release: func() { b.h.Untrack(s) }}, nil
		},
		PeerName: func(id string) string { f, _ := b.h.Friend(id); return f.Name },
	}
}

func waitCaption(t *testing.T, tk *peergw.Talk) contract.Caption {
	t.Helper()
	sub := tk.Session.Subscribe(queue.Reliable, 64, contract.KindText)
	defer sub.Close()
	select {
	case f := <-sub.C():
		var c contract.Caption
		if err := json.Unmarshal(f.Data, &c); err != nil {
			t.Fatal(err)
		}
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("viewer got no caption")
	}
	return contract.Caption{}
}

// 只给配对的节点用：本机不开会话，这一路自己选（A 没允许替 B 调 → 本机调），字幕到 A。
func TestPeersOnly(t *testing.T) {
	a := newCore(t, "A", nil)
	b := newCore(t, "B", map[string]engine.Profile{"cap": {Driver: "pipeline-test-captioner"}})
	befriend(t, a, b)
	log := &peerStatusLog{ch: make(chan Status, 64)}
	p, err := Start(nil, b.ten, Models(b.ten, nil), Config{Kind: Speak, Mic: PluginInputPrefix + "x", Target: "en", Peers: []string{a.id.ID()}}, callbacks(b, log, make(chan Caption, 64)))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	tk := <-a.talks
	if tk.Decision.Route != peergw.RouteSelf || strings.Contains(tk.Decision.Reason, "转发") {
		t.Fatalf("decision %s", tk.Decision)
	}
	if c := waitCaption(t, tk); c.Text != "第 1 句" {
		t.Fatalf("caption %+v", c)
	}
	st := log.wait(t, func(s Status) bool { return len(s.Peers) == 1 && s.Peers[0].State == StateRunning })
	if st.Model != nil || st.Peers[0].Route != peergw.RouteSelf || st.Peers[0].Name != "A" {
		t.Fatalf("status %+v", st)
	}
	// 停掉最后一路：A 那边结束。
	if n := p.RemovePeer(a.id.ID()); n != 0 {
		t.Fatalf("left %d", n)
	}
	<-tk.Session.Done()
}

// 开着本机字幕：本机只开一个会话，字幕本机显示一份、原样转给对方节点一份（A 允许用令牌也不另开）。
func TestLocalOutputsRelay(t *testing.T) {
	a := newCore(t, "A", nil)
	b := newCore(t, "B", map[string]engine.Profile{"cap": {Driver: "pipeline-test-captioner"}})
	befriend(t, a, b)
	on := true
	a.h.Update(b.id.ID(), pairing.Patch{AllowToken: &on})
	log := &peerStatusLog{ch: make(chan Status, 64)}
	caps := make(chan Caption, 64)
	p, err := Start(nil, b.ten, Models(b.ten, nil), Config{Kind: Speak, Mic: PluginInputPrefix + "x", Target: "en", Captions: true, Peers: []string{a.id.ID()}}, callbacks(b, log, caps))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	tk := <-a.talks
	if tk.Decision.Route != peergw.RouteSelf || !strings.Contains(tk.Decision.Reason, "转发") {
		t.Fatalf("decision %s", tk.Decision)
	}
	got := waitCaption(t, tk)
	select {
	case c := <-caps:
		if c.Text != got.Text {
			t.Fatalf("local %q, peer %q", c.Text, got.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no local caption")
	}
	st := log.wait(t, func(s Status) bool {
		return s.State == StateRunning && len(s.Peers) == 1 && s.Peers[0].State == StateRunning
	})
	if st.Model == nil {
		t.Fatalf("status %+v", st)
	}
	if n := len(b.ten.Sessions()); n != 1 {
		t.Fatalf("B opened %d sessions, want 1", n)
	}
}

// 对方没加本机：这一路被拒、不再重试；只给配对的节点用的流水线一路都不剩就停下并报错。
func TestPeerRejectedStopsPeersOnly(t *testing.T) {
	a := newCore(t, "A", nil)
	b := newCore(t, "B", map[string]engine.Profile{"cap": {Driver: "pipeline-test-captioner"}})
	ca, _ := a.h.Code()
	b.h.Add(ca, "") // 只有 B 加了 A
	log := &peerStatusLog{ch: make(chan Status, 64)}
	p, err := Start(nil, b.ten, Models(b.ten, nil), Config{Kind: Speak, Mic: PluginInputPrefix + "x", Target: "en", Peers: []string{a.id.ID()}}, callbacks(b, log, make(chan Caption, 64)))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline kept running")
	}
	st := log.wait(t, func(s Status) bool { return s.State == StateError })
	if !strings.Contains(st.Detail, "A") || len(st.Peers) != 1 || st.Peers[0].State != StateError {
		t.Fatalf("status %+v", st)
	}
}

func TestNoOutputs(t *testing.T) {
	if _, err := Start(nil, nil, nil, Config{Kind: Speak, Target: "en"}, Callbacks{}); err != ErrNoOutput {
		t.Fatalf("got %v", err)
	}
	if _, err := Start(nil, nil, nil, Config{Kind: Listen, Program: "x", Target: "en", Peers: []string{"a"}}, Callbacks{TalkTo: func(context.Context, TalkRequest) (PeerTalk, error) { return PeerTalk{}, nil }}); err == nil {
		t.Fatal("listen with peers accepted")
	}
}
