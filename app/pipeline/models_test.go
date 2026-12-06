package pipeline

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	nodedrv "github.com/w23x0/Vox/drivers/node"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// 没填密钥的厂商的模型也列出来，但标明原因；填了谁的就能用谁的。
func TestModelsAndPick(t *testing.T) {
	if ms := Models(nil); len(ms) == 0 {
		t.Fatal("一把密钥都没有时也应列出各家预设")
	} else {
		for _, m := range ms {
			if m.Unavailable == "" || !strings.Contains(m.Unavailable, m.VendorName) {
				t.Fatalf("%s：没密钥时应说明缺哪家的密钥，实际 %q", m.Name, m.Unavailable)
			}
		}
	}
	if _, err := Pick(Models(nil), "", "", "zh", LanguageName); err != ErrNoModel {
		t.Fatalf("没有可用模型时应报 ErrNoModel，实际 %v", err)
	}

	eng := engine.New(nil)
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: Profiles(map[string]string{"dashscope": "sk-test"})})
	if err != nil {
		t.Fatal(err)
	}
	ms := Models(ten)
	avail := map[string]bool{}
	for _, m := range ms {
		if m.Unavailable == "" {
			avail[m.Name] = true
			if m.Translate == nil {
				t.Fatalf("%s：可用的模型应带上语种能力", m.Name)
			}
		}
	}
	if !avail["dashscope/livetranslate"] || !avail["dashscope/livetranslate-src"] || avail["openai/translate"] {
		t.Fatalf("可用模型不对：%v", avail)
	}

	for _, c := range []struct{ src, dst, want string }{
		{"", "zh", "dashscope/livetranslate"},       // 自动识别：排在前面的 3.8
		{"auto", "en", "dashscope/livetranslate"},   // 同上
		{"ja", "zh", "dashscope/livetranslate-src"}, // 指定源语种只有 3.5 能做
		{"yue", "zh", "dashscope/livetranslate-src"},
	} {
		m, err := Pick(ms, "", c.src, c.dst, LanguageName)
		if err != nil || m.Name != c.want {
			t.Fatalf("%s→%s：应选 %s，实际 %s %v", c.src, c.dst, c.want, m.Name, err)
		}
	}
	// 指定了做不到的模型：报出原因，不悄悄换成别的。
	if _, err := Pick(ms, "dashscope/livetranslate", "ja", "zh", LanguageName); err == nil || !strings.Contains(err.Error(), "只能自动识别") {
		t.Fatalf("3.8 指定源语种应报只能自动识别，实际 %v", err)
	}
	if _, err := Pick(ms, "openai/translate", "", "zh", LanguageName); err == nil || !strings.Contains(err.Error(), "未填写") {
		t.Fatalf("没密钥的模型应报缺密钥，实际 %v", err)
	}
	if _, err := Pick(ms, "", "", "xx", LanguageName); err == nil || !strings.Contains(err.Error(), "xx") {
		t.Fatalf("谁都做不到时应说明是哪对语种，实际 %v", err)
	}
}

// 路线来自内核的会话信息：本机直连、经自己的机器、经别人的节点要说清楚。
func TestRouteOf(t *testing.T) {
	m := Model{VendorName: "阿里云百炼", Title: "实时翻译"}
	names := func(id string) string {
		if id == "abc" {
			return "小王的笔记本"
		}
		return ""
	}
	r := routeOf(engine.SessionInfo{Security: contract.SecurityDirect}, m, names)
	if r.Machine != "本机" || r.Path != "直连" || r.Vendor != "阿里云百炼" {
		t.Fatalf("本机直连：%+v", r)
	}
	r = routeOf(engine.SessionInfo{Node: "abc", Security: contract.SecurityOther}, m, names)
	if r.Machine != "小王的笔记本" || r.Node != "abc" || !strings.Contains(r.Path, "别人") {
		t.Fatalf("经别人的节点：%+v", r)
	}
	// 送给听的人：三段换成毫秒，听的人取平均。
	r = routeOf(engine.SessionInfo{Node: "abc", Legs: &engine.Legs{Up: 20 * time.Millisecond, Model: 300 * time.Millisecond,
		Down: map[string]time.Duration{"b": 10 * time.Millisecond, "c": 30 * time.Millisecond}}}, m, names)
	if l := r.Legs; l == nil || l.Up != 20 || l.Model != 300 || l.Down != 20 || l.Total != 340 || l.Worst != 350 || l.Listeners != 2 {
		t.Fatalf("三段：%+v", r.Legs)
	}
	// 名单里没有的机器：不编名字，界面显示身份前几位。
	r = routeOf(engine.SessionInfo{Node: "xyz", Security: contract.SecurityOwn}, m, names)
	if r.Machine != "" || r.Node != "xyz" {
		t.Fatalf("没起名字的机器：%+v", r)
	}
}

// 没填密钥，但借到了别的电脑上的同名模型：模型列表里它可用（能力声明是上次问到的，对方不在线也一样）。
func TestModelsBorrowed(t *testing.T) {
	idPath := filepath.Join(t.TempDir(), "identity") // 不碰 ~/.config/vox
	id, err := stream.LoadOrCreateIdentity(idPath)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := stream.Issue(id, stream.NodeAddr(id.PublicKey()), stream.Caveats{Rights: stream.RightCall, NotAfter: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	remote := Profiles(map[string]string{"dashscope": "sk-test"})
	eng := engine.New(nil)
	ref, err := eng.AddTenant(engine.TenantConfig{ID: "ref", Profiles: remote})
	if err != nil {
		t.Fatal(err)
	}
	var ps []node.Profile
	for _, pi := range ref.Profiles() {
		ps = append(ps, node.Profile{Name: pi.Name, Spec: pi.Spec})
	}
	ps = append(ps, node.Profile{Name: "friend-only", Spec: ps[0].Spec})
	merged, _, err := nodedrv.Merge(Profiles(nil), []nodedrv.Machine{{URL: "ws://127.0.0.1:1/v1/node", Token: tok.String(), Profiles: ps, Identity: idPath}})
	if err != nil {
		t.Fatal(err)
	}
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: merged})
	if err != nil {
		t.Fatal(err)
	}
	avail := map[string]string{}
	for _, m := range Models(ten) {
		if m.Unavailable == "" {
			avail[m.Name] = m.VendorName
		}
	}
	if avail["dashscope/livetranslate"] == "" || avail["friend-only"] != "别的电脑" || avail["openai/translate"] != "" {
		t.Fatalf("借来的模型：%v", avail)
	}
}
