package pipeline

import (
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// 测试里不碰真实环境变量：各家 driver 在没填密钥时会退回读它们。
func clearKeyEnv(t *testing.T) {
	for _, e := range []string{"DASHSCOPE_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "VOX_OPENAI_ENDPOINT", "VOX_ALIYUN_ENDPOINT", "VOX_GEMINI_ENDPOINT"} {
		t.Setenv(e, "")
	}
}

// 只列打得开、声明了实时翻译的模型，顺序按渠道；填了谁的密钥就能用谁的。
func TestModelsAndPick(t *testing.T) {
	clearKeyEnv(t)
	chs := channel.Defaults()
	profiles, entries := channel.Build(chs, nil)
	if len(profiles) != 0 || len(Models(nil, entries)) != 0 {
		t.Fatalf("一把密钥都没有时不该有模型：%v", profiles)
	}
	if _, err := Pick(Models(nil, entries), "", "", "zh", true, LanguageName); err != ErrNoModel {
		t.Fatalf("没有可用模型时应报 ErrNoModel，实际 %v", err)
	}

	profiles, entries = channel.Build(chs, map[string]string{"dashscope": "sk-test"})
	eng := engine.New(nil)
	ten, err := eng.AddTenant(engine.TenantConfig{ID: "t", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	ms := Models(ten, entries)
	var names []string
	for _, m := range ms {
		names = append(names, m.Name)
		if m.Translate == nil || m.Channel != "阿里云百炼" {
			t.Fatalf("%s：应带上语种能力和渠道名：%+v", m.Name, m)
		}
	}
	// 文本模型 qwen-flash 打得开，但不是实时翻译，不列。
	if strings.Join(names, ",") != live38+","+live35 {
		t.Fatalf("可用模型不对：%v", names)
	}

	for _, c := range []struct{ src, dst, want string }{
		{"", "zh", live38},     // 自动识别：排在前面的 3.8
		{"auto", "en", live38}, // 同上
		{"ja", "zh", live35},   // 指定源语种只有 3.5 能做
		{"yue", "zh", live35},
	} {
		m, err := Pick(ms, "", c.src, c.dst, true, LanguageName)
		if err != nil || m.Name != c.want {
			t.Fatalf("%s→%s：应选 %s，实际 %s %v", c.src, c.dst, c.want, m.Name, err)
		}
	}
	// 指定了做不到的模型：报出原因（带渠道名），不悄悄换成别的。
	if _, err := Pick(ms, live38, "ja", "zh", true, LanguageName); err == nil || !strings.Contains(err.Error(), "只能自动识别") || !strings.Contains(err.Error(), "阿里云百炼 / ") {
		t.Fatalf("3.8 指定源语种应报只能自动识别，实际 %v", err)
	}
	if _, err := Pick(ms, "openai/gpt-realtime-translate", "", "zh", true, LanguageName); err == nil || !strings.Contains(err.Error(), "用不了") {
		t.Fatalf("没密钥的模型应报用不了，实际 %v", err)
	}
	// 希腊语百炼只能只出文本：开着译音谁都做不到，只开字幕时选得到。
	if _, err := Pick(ms, "", "", "el", true, LanguageName); err == nil {
		t.Fatal("开着译音不该能译成希腊语")
	}
	if m, err := Pick(ms, "", "", "el", false, LanguageName); err != nil || m.Name != live38 || !TextOnly(m, false) {
		t.Fatalf("只开字幕应选 3.8 并只出文字，实际 %s %v", m.Name, err)
	}
	if _, err := Pick(ms, "", "", "xx", true, LanguageName); err == nil || !strings.Contains(err.Error(), "xx") {
		t.Fatalf("谁都做不到时应说明是哪对语种，实际 %v", err)
	}
}

// 同一个模型挂在两个渠道下就列两条，标上各自的渠道名。
func TestSameModelTwoChannels(t *testing.T) {
	clearKeyEnv(t)
	chs := []channel.Channel{
		{ID: "a", Name: "账号 A", Driver: "dashscope", Models: []channel.Model{{ID: "qwen3.8-livetranslate-flash-realtime"}}},
		{ID: "b", Name: "反代 B", Driver: "dashscope", Endpoint: "https://proxy.example.com/ds", Models: []channel.Model{{ID: "qwen3.8-livetranslate-flash-realtime"}}},
	}
	if err := channel.Validate(chs); err != nil {
		t.Fatal(err)
	}
	profiles, entries := channel.Build(chs, map[string]string{"a": "k1", "b": "k2"})
	ten, err := engine.New(nil).AddTenant(engine.TenantConfig{ID: "t", Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	ms := Models(ten, entries)
	if len(ms) != 2 || ms[0].Label() != "账号 A / qwen3.8-livetranslate-flash-realtime" || ms[1].Name != "b/qwen3.8-livetranslate-flash-realtime" || ms[1].Channel != "反代 B" {
		t.Fatalf("两个渠道应各列一条：%+v", ms)
	}
}

const (
	live38 = "dashscope/qwen3.8-livetranslate-flash-realtime"
	live35 = "dashscope/qwen3.5-livetranslate-flash-realtime"
)

// 路线来自内核的会话信息：本机直连、经自己的机器、经别人的节点要说清楚。
func TestRouteOf(t *testing.T) {
	m := Model{Channel: "阿里云百炼", Title: "实时翻译"}
	names := func(id string) string {
		if id == "abc" {
			return "小王的笔记本"
		}
		return ""
	}
	r := routeOf(engine.SessionInfo{Security: contract.SecurityDirect}, m, names)
	if r.Machine != "本机" || r.Path != "直连" || r.Channel != "阿里云百炼" {
		t.Fatalf("本机直连：%+v", r)
	}
	r = routeOf(engine.SessionInfo{Node: "abc", Security: contract.SecurityOther}, m, names)
	if r.Machine != "小王的笔记本" || r.Node != "abc" || !strings.Contains(r.Path, "别人") {
		t.Fatalf("经别人的节点：%+v", r)
	}
	// 名单里没有的机器：不编名字，界面显示身份前几位。
	r = routeOf(engine.SessionInfo{Node: "xyz", Security: contract.SecurityOwn}, m, names)
	if r.Machine != "" || r.Node != "xyz" {
		t.Fatalf("没起名字的机器：%+v", r)
	}
}
