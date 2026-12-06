package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/gateway/entry"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// 「B 直接看 A 的字」整条走自家 HTTP / WS：A 用 /v1/captions 建流、给 B 生成邀请，B 拿邀请 Listen；
// A 用 /v1/ws?deliver= 开会话，选中出字快的中继，B 在那台收到字；/v1/sessions/{id} 报选了谁和三段延迟；
// 撤销后 B 被踢。外加几种出错：流不存在 404、本机调的 profile 422。
func TestDeliverOverHTTP(t *testing.T) {
	dir := t.TempDir()
	a, aPath := ident(t, dir, "a")
	b, _ := ident(t, dir, "b")
	fast := newRelay(t, "fast", `{}`, true)
	slow := newRelay(t, "slow", `{"delay_ms":150}`, true)
	nodeCfg := func(r *relayNode) engine.Profile {
		return engine.Profile{Driver: "node", Config: cfg(t, map[string]any{"url": r.url, "token": r.callTok(t, a).String(), "profile": "echo", "identity": aPath})}
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	if _, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo"},
		"slow":  nodeCfg(slow),
		"fast":  nodeCfg(fast),
		"r":     {Route: &engine.RouteConfig{Candidates: []string{"local", "slow", "fast"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	caps, err := vnode.NewCaptions(vnode.CaptionsOptions{Identity: a, Path: filepath.Join(dir, "captions.json")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caps.Close)
	const token = "local-token"
	h, err := entry.New(entry.Config{Engine: e, DefaultTenant: "a", Token: token, Captions: caps})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(h)
	t.Cleanup(hs.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := func(method, path string, body any, want int, out any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			bb, _ := json.Marshal(body)
			rd = bytes.NewReader(bb)
		}
		req, _ := http.NewRequestWithContext(ctx, method, hs.URL+path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s (want %d)", method, path, resp.StatusCode, raw, want)
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, path, err, raw)
			}
		}
	}

	var ci vnode.CaptionInfo
	call("POST", "/v1/captions", map[string]any{}, http.StatusCreated, &ci)
	if !ci.Sealed || ci.ID == "" {
		t.Fatalf("caption %+v", ci)
	}
	var added struct {
		Invite string               `json:"invite"`
		Relays []engine.ListenRelay `json:"relays"`
	}
	call("POST", "/v1/captions/"+ci.ID+"/listeners", map[string]any{"machine": b.ID(), "name": "B", "profile": "r"}, http.StatusOK, &added)
	if len(added.Relays) != 2 {
		t.Fatalf("relays %+v", added.Relays)
	}
	inv, err := vnode.ParseInvite(added.Invite)
	if err != nil {
		t.Fatal(err)
	}
	// 出错的几种：流不存在、本机调的 profile、没有能代送的 profile 时加听众。
	call("POST", "/v1/unary", map[string]any{"profile": "r", "input": "x", "deliver": "nope"}, http.StatusNotFound, nil)
	call("POST", "/v1/unary", map[string]any{"profile": "local", "input": "x", "deliver": ci.ID}, http.StatusUnprocessableEntity, nil)
	call("POST", "/v1/captions/"+ci.ID+"/listeners", map[string]any{"machine": b.ID(), "profile": "local"}, http.StatusUnprocessableEntity, nil)

	// 两台各调一次，A 有「出第一个字」的实测。
	for _, p := range []string{"slow", "fast"} {
		call("POST", "/v1/unary", map[string]any{"profile": p, "input": "热身"}, http.StatusOK, nil)
	}

	subscribed := make(chan string, 8)
	out := make(chan contract.Frame, 64)
	lerr := make(chan error, 1)
	go func() {
		lerr <- vnode.Listen(ctx, vnode.ListenOptions{
			Identity: b, Token: inv.Token, Relays: inv.Relays, ProbeEvery: time.Hour,
			OnSubscribe: func(relay string, err error) {
				if err == nil {
					subscribed <- relay
				}
			},
		}, out)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var res []engine.ProbeResult
		call("POST", "/v1/profiles/r/probe", nil, http.StatusOK, &res)
		n := 0
		for _, r := range res {
			if _, ok := r.Listeners[b.ID()]; ok && r.Relay {
				n++
			}
		}
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listener rtt never reported: %+v", res)
		}
	}

	c, _, err := websocket.Dial(ctx, ws(hs.URL)+"/v1/ws?profile=r&mode=duplex&deliver="+ci.ID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	read := func() gateway.JSONFrame {
		t.Helper()
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var j gateway.JSONFrame
		if err := json.Unmarshal(msg, &j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	first := read()
	if first.Kind != "control" || first.Codec != gateway.CtlSession {
		t.Fatalf("first frame %+v", first)
	}
	var info engine.SessionInfo
	call("GET", "/v1/sessions/"+first.Text, nil, http.StatusOK, &info)
	if info.Via != "fast" || info.Node != fast.id.ID() {
		t.Fatalf("picked %q (%s), want fast", info.Via, info.Node)
	}
	if info.Legs == nil || info.Legs.Up <= 0 || info.Legs.Model <= 0 || info.Legs.Down[b.ID()] <= 0 {
		t.Fatalf("legs %+v", info.Legs)
	}
	select {
	case relay := <-subscribed:
		if relay != fast.url {
			t.Fatalf("B subscribed at %s, want %s", relay, fast.url)
		}
	case <-ctx.Done():
		t.Fatal("B never subscribed")
	}
	// 加密流：等中继和 B 都拿到密钥再说话，免得第一句被缓冲后顺序难判断。
	for {
		var got vnode.CaptionInfo
		call("GET", "/v1/captions/"+ci.ID, nil, http.StatusOK, &got)
		if got.Members >= 2 {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("members = %d", got.Members)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, w := range []string{"一", "二"} {
		msg, _ := json.Marshal(gateway.JSONFrame{Kind: "text", Text: w})
		if err := c.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatal(err)
		}
		for got := ""; got != w; {
			select {
			case f := <-out:
				if f.Kind == contract.KindText {
					got = string(f.Data)
				}
			case <-ctx.Done():
				t.Fatalf("B never got %q", w)
			}
		}
		// A 自己的会话照样有输出（中间夹着 turn_end 等控制帧）。
		for {
			j := read()
			if j.Kind != "text" {
				continue
			}
			if j.Text != w {
				t.Fatalf("A's own output %+v, want %q", j, w)
			}
			break
		}
	}

	call("DELETE", "/v1/captions/"+ci.ID+"/listeners/"+b.ID(), nil, http.StatusNoContent, nil)
	select {
	case err := <-lerr:
		if !errors.Is(err, stream.ErrRevoked) {
			t.Fatalf("listen after revoke: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("B not cut after revoke")
	}
	call("DELETE", "/v1/captions/"+ci.ID+"/listeners/"+b.ID(), nil, http.StatusNotFound, nil)
	_ = c.Close(websocket.StatusNormalClosure, "")
}

// 给听的人准备的候选中继：路线里只列经别的机器直连的那几台（本机调的不算），同一台只列一次；
// 每台的「只能量」凭证绑定听的人，过期时间不超过 A 手里那张；量过说不能代送的跳过。
func TestListenRelays(t *testing.T) {
	dir := t.TempDir()
	a, aPath := ident(t, dir, "a")
	b, _ := ident(t, dir, "b")
	fast := newRelay(t, "fast", `{}`, true)
	plain := newRelay(t, "plain", `{}`, false)
	nodeCfg := func(r *relayNode) engine.Profile {
		return engine.Profile{Driver: "node", Config: cfg(t, map[string]any{"url": r.url, "token": r.callTok(t, a).String(), "profile": "echo", "identity": aPath})}
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: map[string]engine.Profile{
		"local": {Driver: "echo"},
		"fast":  nodeCfg(fast),
		"fast2": nodeCfg(fast), // 同一台，另一个名字
		"plain": nodeCfg(plain),
		"r":     {Route: &engine.RouteConfig{Candidates: []string{"local", "fast", "fast2", "plain"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := time.Now().Add(10 * 24 * time.Hour) // 超过 A 手里凭证的一小时
	rs, err := ten.ListenRelays("r", b.ID(), want)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].Node != fast.id.ID() || rs[1].Node != plain.id.ID() {
		t.Fatalf("relays %+v", rs)
	}
	pt, err := stream.ParseToken(rs[0].Probe)
	if err != nil {
		t.Fatal(err)
	}
	if !pt.NotAfter().Before(time.Now().Add(2 * time.Hour)) {
		t.Fatalf("probe token outlives the call token: %v", pt.NotAfter())
	}
	if _, err := ten.ListenRelays("local", b.ID(), want); !errors.Is(err, engine.ErrNoRoute) {
		t.Fatalf("local: %v", err)
	}
	// 量过之后知道 plain 不能代送。
	if _, err := ten.Probe(context.Background(), "r"); err != nil {
		t.Fatal(err)
	}
	if rs, err := ten.ListenRelays("", b.ID(), want); err != nil || len(rs) != 1 || rs[0].Node != fast.id.ID() {
		t.Fatalf("after probe: %+v %v", rs, err)
	}
}
