package channel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearKeyEnv(t *testing.T) {
	for _, e := range []string{"DASHSCOPE_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "VOX_OPENAI_ENDPOINT", "VOX_ALIYUN_ENDPOINT", "VOX_GEMINI_ENDPOINT"} {
		t.Setenv(e, "")
	}
}

// 内置渠道：每个协议一个，ID 是 driver 名（老版本按厂商存的钥匙串条目同名），带官方已知模型。
func TestDefaults(t *testing.T) {
	chs := Defaults()
	var ids []string
	for _, c := range chs {
		ids = append(ids, c.ID)
		if c.Endpoint != "" || len(c.Models) == 0 || c.Name == "" {
			t.Errorf("%+v", c)
		}
	}
	if strings.Join(ids, ",") != "dashscope,gemini,openai" {
		t.Fatalf("ids %v", ids)
	}
	if err := Validate(chs); err != nil {
		t.Fatal(err)
	}
	// 旧版预设名都对得上内置渠道里的模型。
	have := map[string]bool{}
	for _, c := range chs {
		for _, m := range c.Models {
			have[ProfileName(c.ID, m.ID)] = true
		}
	}
	for old, n := range oldPresets {
		if !have[n] || MigrateModel(old) != n {
			t.Errorf("%s → %s 不在内置渠道里", old, n)
		}
	}
	if MigrateModel("ollama/x") != "ollama/x" || MigrateModel("") != "" {
		t.Error("别的名字应原样返回")
	}
}

func TestNewID(t *testing.T) {
	taken := map[string]bool{"openai": true, "ollama": true}
	has := func(id string) bool { return taken[id] }
	for _, c := range []struct{ name, driver, want string }{
		{"Ollama 本机", "openai", "ollama-2"},
		{"My  Proxy_1", "openai", "my-proxy-1"},
		{"阿里云百炼", "dashscope", "dashscope"},
		{"中转", "openai", "openai-2"},
		{"  ", "gemini", "gemini"},
	} {
		if got := NewID(c.name, c.driver, has); got != c.want {
			t.Errorf("%q: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Channel{ID: "a", Name: "A", Driver: "openai", Models: []Model{{ID: "m", API: "chat"}}}
	if err := Validate([]Channel{ok}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][]Channel{
		"重复 ID":  {ok, {ID: "a", Name: "B", Driver: "openai"}},
		"重名":     {ok, {ID: "b", Name: "A", Driver: "openai"}},
		"ID 带斜杠": {{ID: "a/b", Name: "A", Driver: "openai"}},
		"没编进的协议": {{ID: "a", Name: "A", Driver: "nope"}},
		"不支持选接口": {{ID: "a", Name: "A", Driver: "dashscope", Models: []Model{{ID: "m", API: "chat"}}}},
		"未知接口":   {{ID: "a", Name: "A", Driver: "openai", Models: []Model{{ID: "m", API: "bogus"}}}},
		"模型重复":   {{ID: "a", Name: "A", Driver: "openai", Models: []Model{{ID: "m"}, {ID: "m"}}}},
		"模型名为空":  {{ID: "a", Name: "A", Driver: "openai", Models: []Model{{ID: ""}}}},
		"地址不对":   {{ID: "a", Name: "A", Driver: "openai", Endpoint: "localhost:11434"}},
		"名字为空":   {{ID: "a", Name: "", Driver: "openai"}},
	} {
		if err := Validate(c); err == nil {
			t.Errorf("%s：应报错", name)
		}
	}
}

// Build：打不开的模型不交给租户，原因记下；没填密钥的说「未填写密钥」，自定义地址的本机服务不填密钥也打得开。
func TestBuild(t *testing.T) {
	clearKeyEnv(t)
	chs := []Channel{
		{ID: "ds", Name: "百炼", Driver: "dashscope", Models: []Model{{ID: "qwen-flash"}}},
		{ID: "local", Name: "本机", Driver: "openai", Endpoint: "http://127.0.0.1:11434/v1", Models: []Model{{ID: "llama3", Title: "Llama 3"}}},
		{ID: "gone", Name: "没编进来", Driver: "nope", Models: []Model{{ID: "x"}}},
	}
	profiles, entries := Build(chs, nil)
	if len(profiles) != 1 || profiles["local/llama3"].Driver != "openai" {
		t.Fatalf("profiles %v", profiles)
	}
	want := []Entry{
		{Profile: "ds/qwen-flash", Channel: "ds", ChannelName: "百炼", Title: "qwen-flash", Unavailable: "未填写密钥"},
		{Profile: "local/llama3", Channel: "local", ChannelName: "本机", Title: "Llama 3"},
		{Profile: "gone/x", Channel: "gone", ChannelName: "没编进来", Title: "x", Unavailable: "这个版本没有编进协议 nope"},
	}
	for i, e := range entries {
		if e != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, e, want[i])
		}
	}
	profiles, _ = Build(chs, map[string]string{"ds": "k"})
	if _, ok := profiles["ds/qwen-flash"]; !ok {
		t.Fatal("填了密钥应打得开")
	}
}

// 渠道文件：没有时返回内置渠道（fresh），写进去再读出来一样；坏文件报错，不当成第一次。
func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vox", "app-channels.json")
	chs, fresh, err := Load(path)
	if err != nil || !fresh || len(chs) != 3 {
		t.Fatalf("没有文件：%v %v %v", len(chs), fresh, err)
	}
	chs = append(chs[:1], Channel{ID: "local", Name: "本机", Driver: "openai", Endpoint: "http://127.0.0.1:11434/v1", Models: []Model{{ID: "m", API: "chat"}}})
	if err := Save(path, chs); err != nil {
		t.Fatal(err)
	}
	got, fresh, err := Load(path)
	if err != nil || fresh || len(got) != 2 || got[1].Models[0].API != "chat" {
		t.Fatalf("读回：%+v %v %v", got, fresh, err)
	}
	// 删光了也是「有文件」：不会再冒出内置渠道。
	if err := Save(path, nil); err != nil {
		t.Fatal(err)
	}
	if got, fresh, err = Load(path); err != nil || fresh || len(got) != 0 {
		t.Fatalf("空列表：%+v %v %v", got, fresh, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := Load(path); err == nil || fresh {
		t.Fatalf("坏文件应报错：%v %v", fresh, err)
	}
}
