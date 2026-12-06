package node

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/stream"
)

func TestNormalizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.20:8787":               "ws://192.168.1.20:8787/v1/node",
		"192.168.1.20":                    "ws://192.168.1.20:8787/v1/node",
		" ws://host:9000/v1/node ":        "ws://host:9000/v1/node",
		"http://host:9000":                "ws://host:9000/v1/node",
		"https://node.example/x/v1/node":  "wss://node.example:8787/x/v1/node",
		"[fe80::1]:8787":                  "ws://[fe80::1]:8787/v1/node",
		"ws://host:9000/v1/node?a=1#frag": "ws://host:9000/v1/node",
	} {
		got, err := NormalizeURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://host", "ws://"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("NormalizeURL(%q) 应报错", bad)
		}
	}
}

// A 借 B：List 问到 B 的模型，Merge 和本机同名模型合成路线；列表里只有一个名字，本机调走本机，
// 本机候选失败时换到 B；B 不在线时照样按上次问到的配起来（准备失败再换路）。
func TestBorrowListMerge(t *testing.T) {
	w := newWorld(t, `{"upstream":"p/x"}`)
	tok := w.issue(t, w.b, stream.RightCall, w.a.PublicKey(), nil)
	if id, err := TokenNode(tok.String()); err != nil || id != w.b.ID() {
		t.Fatalf("TokenNode = %q %v", id, err)
	}
	if _, err := TokenNode(w.issue(t, w.s, stream.RightSignal, w.a.PublicKey(), nil).String()); err != nil {
		// 牵线凭证的地址也是节点地址；能取出 ID，真正能不能调由对方验权限。
		t.Fatalf("牵线凭证：%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ps, err := List(ctx, w.nodeURL, tok.String(), w.a)
	if err != nil || len(ps) != 1 || ps[0].Name != "echo" || ps[0].Spec == nil {
		t.Fatalf("List = %+v %v", ps, err)
	}

	local := map[string]engine.Profile{
		"echo":  {Driver: "echo", Config: json.RawMessage(`{"delay_ms":1}`)},
		"other": {Driver: "echo"},
	}
	profiles, mine, err := Merge(local, []Machine{{URL: w.nodeURL, Token: tok.String(), Mine: true, Profiles: ps, Identity: w.aPath}})
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 1 || mine[0] != w.b.ID() || local["echo"].Hidden {
		t.Fatalf("mine = %v；local 不该被改", mine)
	}
	for _, n := range []string{"echo@local", "echo@" + w.b.ID()[:12]} {
		if !profiles[n].Hidden {
			t.Fatalf("%s 应是藏起来的候选：%+v", n, profiles[n])
		}
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "a", Profiles: profiles, MyMachines: mine})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ten.Profiles() {
		names = append(names, p.Name)
		if p.Name == "echo" && (p.Route == nil || len(p.Route.Candidates) != 2 || p.Route.Candidates[1].Security != contract.SecurityOwn) {
			t.Fatalf("echo 路线：%+v", p.Route)
		}
	}
	if len(names) != 2 || names[0] != "echo" || names[1] != "other" {
		t.Fatalf("列表 = %v", names)
	}
	// 都没测过时按配置顺序先走本机；下一次没测过的 B 先试一次（选路给每条路都攒实测数据）。
	info, got, err := roundTrip(t, ten, "echo", "hi")
	if err != nil || got != "hi" || info.Node != "" || info.Security != contract.SecurityDirect {
		t.Fatalf("本机：%+v %q %v", info, got, err)
	}
	info, got, err = roundTrip(t, ten, "echo", "hi")
	if err != nil || got != "hi" || info.Node != w.b.ID() || info.Security != contract.SecurityOwn {
		t.Fatalf("经 B：%+v %q %v", info, got, err)
	}

	// 不在线：配置照样起得来，候选准备失败时换回本机。
	off, _, err := Merge(map[string]engine.Profile{"echo": {Driver: "echo"}},
		[]Machine{{URL: "ws://127.0.0.1:1/v1/node", Token: tok.String(), Profiles: ps}})
	if err != nil {
		t.Fatal(err)
	}
	ten2, err := e.AddTenant(engine.TenantConfig{ID: "a2", Profiles: off})
	if err != nil {
		t.Fatal(err)
	}
	info, got, err = roundTrip(t, ten2, "echo", "yo")
	if err != nil || got != "yo" || info.Node != "" {
		t.Fatalf("对方不在线时：%+v %q %v", info, got, err)
	}
	// 对方不在线时，借来的候选的能力声明用的是上次问到的。
	only, _, err := Merge(nil, []Machine{{URL: "ws://127.0.0.1:1/v1/node", Token: tok.String(), Profiles: ps}})
	if err != nil {
		t.Fatal(err)
	}
	ten3, err := e.AddTenant(engine.TenantConfig{ID: "a3", Profiles: only})
	if err != nil {
		t.Fatal(err)
	}
	if p := ten3.Profiles(); len(p) != 1 || p[0].Spec == nil || p[0].Spec.Upstream != "p/x" || p[0].Spec.Node != w.b.ID() {
		t.Fatalf("不在线时的能力声明：%+v", p)
	}

	// 只有别的机器有的模型：也是路线，没有本机候选。
	if only["echo"].Route == nil || len(only["echo"].Route.Candidates) != 1 {
		t.Fatalf("只有远端：%+v", only)
	}
	// 同一台机器加两次。
	if _, _, err := Merge(nil, []Machine{{URL: w.nodeURL, Token: tok.String()}, {URL: w.nodeURL, Token: tok.String()}}); err == nil {
		t.Fatal("重复的机器应报错")
	}
}
