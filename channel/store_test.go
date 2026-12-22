package channel

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func perm(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// 渠道：没有文件时返回内置渠道（fresh），写进去再读出来一样；同协议多个渠道、自定义地址、手填模型都能存；删光了也是「有文件」。
func TestStoreChannels(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vox")
	s := NewStore(dir)
	chs, fresh, err := s.Load()
	if err != nil || !fresh || len(chs) != 3 {
		t.Fatalf("没有文件：%v %v %v", len(chs), fresh, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("Load 不该建目录或文件")
	}
	chs = append(chs[:1],
		Channel{ID: "local", Name: " 本机 ", Driver: "openai", Endpoint: "http://127.0.0.1:11434/v1", Models: []Model{{ID: " my-own-model ", API: "chat"}}},
		Channel{ID: "proxy", Name: "反代", Driver: "dashscope", Endpoint: "https://proxy.example.com/ds", Models: []Model{{ID: "qwen-audio-3.1-asr-flash"}}},
	)
	saved, err := s.Save(chs)
	if err != nil {
		t.Fatal(err)
	}
	if saved[1].Name != "本机" || saved[1].Models[0].ID != "my-own-model" {
		t.Fatalf("应整理首尾空白：%+v", saved[1])
	}
	if runtime.GOOS != "windows" {
		if p := perm(t, filepath.Join(dir, channelsFile)); p != 0o600 {
			t.Fatalf("渠道文件权限 %o", p)
		}
		if p := perm(t, dir); p != 0o700 {
			t.Fatalf("目录权限 %o", p)
		}
	}
	got, fresh, err := s.Load()
	if err != nil || fresh || len(got) != 3 || got[0].Driver != "dashscope" || got[2].Driver != "dashscope" || got[1].Models[0].API != "chat" || got[2].Endpoint != "https://proxy.example.com/ds" {
		t.Fatalf("读回：%+v %v %v", got, fresh, err)
	}
	if _, err := s.Save(nil); err != nil {
		t.Fatal(err)
	}
	if got, fresh, err = s.Load(); err != nil || fresh || len(got) != 0 {
		t.Fatalf("空列表：%+v %v %v", got, fresh, err)
	}
	// 临时文件不留下
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("目录里应只有渠道文件：%v", ents)
	}
}

// 不合法的配置不写，原文件不动。
func TestStoreSaveInvalid(t *testing.T) {
	s := NewStore(t.TempDir())
	good := []Channel{{ID: "a", Name: "A", Driver: "openai", Models: []Model{{ID: "m"}}}}
	if _, err := s.Save(good); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(s.Dir(), channelsFile))
	if _, err := s.Save(append(good, Channel{ID: "b", Name: "A", Driver: "openai"})); err == nil {
		t.Fatal("重名应报错")
	}
	after, _ := os.ReadFile(filepath.Join(s.Dir(), channelsFile))
	if string(before) != string(after) {
		t.Fatal("不合法的配置不该写进去")
	}
}

// 坏文件：读报错（不当成第一次），写也拒绝，文件原样保留。
func TestStoreBrokenFilesAreKept(t *testing.T) {
	for name, content := range map[string]string{
		"JSON 坏了":    "{",
		"顶层为空":       "null",
		"缺少渠道列表":     `{}`,
		"渠道列表为 null": `{"channels":null}`,
		"内容不合法":      `{"channels":[{"id":"a/b","name":"A","driver":"openai","models":[]}]}`,
		"协议没编进来":     `{"channels":[{"id":"a","name":"A","driver":"nope","models":[]}]}`,
	} {
		s := NewStore(t.TempDir())
		path := filepath.Join(s.Dir(), channelsFile)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, fresh, err := s.Load(); err == nil || fresh {
			t.Errorf("%s：Load 应报错：%v %v", name, fresh, err)
		}
		if _, err := s.Save(Defaults()); err == nil {
			t.Errorf("%s：Save 应拒绝覆盖坏文件", name)
		}
		if b, _ := os.ReadFile(path); string(b) != content {
			t.Errorf("%s：坏文件被改了：%s", name, b)
		}
	}

	for _, bad := range []string{`{"ds": "sk-secret-123"`, `null`, `{"ds":null}`, `{"":"sk-secret-123"}`} {
		s := NewStore(t.TempDir())
		path := filepath.Join(s.Dir(), keysFile)
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := s.Keys()
		if err == nil {
			t.Errorf("坏密钥文件应报错：%s", bad)
		} else if strings.Contains(err.Error(), "sk-secret") {
			t.Fatalf("报错里不该带密钥：%v", err)
		}
		if err := s.SetKey("ds", "new"); err == nil {
			t.Fatal("SetKey 应拒绝覆盖坏密钥文件")
		}
		if b, _ := os.ReadFile(path); string(b) != bad {
			t.Fatalf("坏密钥文件被改了：%s", b)
		}
	}
}

// 密钥：没有文件 = 空表；写入权限 0600；空串删除；渠道文件里没有密钥。
func TestStoreKeys(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "vox"))
	keys, err := s.Keys()
	if err != nil || len(keys) != 0 {
		t.Fatalf("%v %v", keys, err)
	}
	if err := s.SetKey("", "x"); err == nil {
		t.Fatal("空 ID 应报错")
	}
	if err := s.SetKey("a", "k1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKey("b", "k2"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKey("a", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKey("missing", ""); err != nil {
		t.Fatal(err)
	}
	keys, err = s.Keys()
	if err != nil || len(keys) != 1 || keys["b"] != "k2" {
		t.Fatalf("%v %v", keys, err)
	}
	path := filepath.Join(s.Dir(), keysFile)
	if runtime.GOOS != "windows" {
		if p := perm(t, path); p != 0o600 {
			t.Fatalf("密钥文件权限 %o", p)
		}
	}
	if _, err := s.Save([]Channel{{ID: "b", Name: "B", Driver: "openai"}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.Dir(), channelsFile)); strings.Contains(string(b), "k2") {
		t.Fatal("渠道文件里不该有密钥")
	}
}

// 密钥文件别人也能读时拒绝读出、拒绝改写（Unix）。
func TestStoreKeysPermission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不查权限位")
	}
	s := NewStore(t.TempDir())
	if err := s.SetKey("a", "k"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), keysFile)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Keys(); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("权限太宽应报错：%v", err)
	}
	if err := s.SetKey("a", "k2"); err == nil {
		t.Fatal("权限太宽时不该写")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.Keys(); err != nil || keys["a"] != "k" {
		t.Fatalf("%v %v", keys, err)
	}
}

// 写不进去（目录只读）时报错，原文件不变。
func TestStoreWriteFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("需要 Unix 非 root 才能用只读目录模拟写失败")
	}
	s := NewStore(t.TempDir())
	if err := s.SetKey("a", "k"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.Dir(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(s.Dir(), 0o700) })
	if err := s.SetKey("a", "k2"); err == nil {
		t.Fatal("只读目录应写失败")
	}
	if _, err := s.Save(Defaults()); err == nil {
		t.Fatal("只读目录应写失败")
	}
	if keys, err := s.Keys(); err != nil || keys["a"] != "k" {
		t.Fatalf("原密钥应不变：%v %v", keys, err)
	}
}

// 读出来的密钥交给 Build：填了密钥的渠道变成 profile。
func TestStoreBuild(t *testing.T) {
	clearKeyEnv(t)
	s := NewStore(t.TempDir())
	chs := []Channel{
		{ID: "a", Name: "账号 A", Driver: "dashscope", Models: []Model{{ID: "qwen-flash"}}},
		{ID: "b", Name: "账号 B", Driver: "dashscope", Models: []Model{{ID: "qwen-flash"}}},
	}
	if _, err := s.Save(chs); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKey("b", "sk-b"); err != nil {
		t.Fatal(err)
	}
	chs, _, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := s.Keys()
	if err != nil {
		t.Fatal(err)
	}
	profiles, entries := Build(chs, keys)
	if _, ok := profiles["b/qwen-flash"]; !ok || len(profiles) != 1 || entries[0].Unavailable != "未填写密钥" {
		t.Fatalf("%v %+v", profiles, entries)
	}
	// 按模型名找：跳过没填密钥的渠道 A。
	if e, err := Pick(entries, "qwen-flash"); err != nil || e.Channel != "b" {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := Pick(entries[:1], "qwen-flash"); !errors.Is(err, ErrNoModel) || !strings.Contains(err.Error(), "未填写密钥") {
		t.Fatal(err)
	}
	if _, err := Pick(entries, "qwen-max"); !errors.Is(err, ErrNoModel) || !strings.Contains(err.Error(), "qwen-max") {
		t.Fatal(err)
	}
}
