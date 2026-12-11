package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/engine"
)

// 测试里不碰真实环境变量：各家 driver 在没填密钥时会退回读它们。
func clearKeyEnv(t *testing.T) {
	for _, e := range []string{"DASHSCOPE_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "VOX_OPENAI_ENDPOINT", "VOX_ALIYUN_ENDPOINT", "VOX_GEMINI_ENDPOINT"} {
		t.Setenv(e, "")
	}
}

// newChannelService 建一个用临时渠道文件和密钥文件的 VoxService（不碰 ~/.config 和真实钥匙串）。
func newChannelService(t *testing.T, chs []channel.Channel) *VoxService {
	t.Helper()
	clearKeyEnv(t)
	keyring.MockInit()
	s := &VoxService{eng: engine.New(nil), running: map[pipeline.Kind]*pipeline.Pipeline{},
		channels: chs, keys: map[string]string{}, chPath: filepath.Join(t.TempDir(), "vox", "app-channels.json")}
	if err := s.rebuild(); err != nil {
		t.Fatal(err)
	}
	return s
}

func statusOf(v ChannelsView, profile string) (ModelStatus, bool) {
	for _, c := range v.Channels {
		for _, st := range c.Status {
			if st.Profile == profile {
				return st, true
			}
		}
	}
	return ModelStatus{}, false
}

// 渠道的增删改：自定义地址的本机服务不填密钥也能用；同一个协议可以有多个渠道；改名不改 profile 名；
// 改动写进渠道文件，密钥只进密钥文件（权限 600）。
func TestChannelsEdit(t *testing.T) {
	s := newChannelService(t, channel.Defaults())
	v := s.Channels()
	if len(v.Channels) != 3 || len(v.Protocols) != 3 {
		t.Fatalf("内置渠道和协议：%+v", v)
	}
	if st, _ := statusOf(v, "dashscope/qwen3.8-livetranslate-flash-realtime"); st.Unavailable != "未填写密钥" {
		t.Fatalf("没填密钥应说明：%+v", st)
	}

	// 新建一个 OpenAI 协议的本机渠道：不填密钥，模型名看不出接口类型的手动指定。
	local := channel.Channel{Name: " Ollama 本机 ", Driver: "openai", Endpoint: "http://127.0.0.1:11434/v1",
		Models: []channel.Model{{ID: "llama3"}, {ID: "my-live", API: "translation"}}}
	v, err := s.SaveChannel(local)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := statusOf(v, "ollama/llama3"); !ok || st.Unavailable != "" || st.Spec == nil {
		t.Fatalf("本机渠道不填密钥应可用：%+v %v", st, ok)
	}
	if i := slices.IndexFunc(s.Models(), func(m pipeline.Model) bool { return m.Name == "ollama/my-live" }); i < 0 || s.Models()[i].Channel != "Ollama 本机" {
		t.Fatalf("指定成实时翻译的模型应出现在流水线的模型列表里：%+v", s.Models())
	}

	// 同一个协议再建一个渠道：ID 不和已有的冲突。
	v, err = s.SaveChannel(channel.Channel{Name: "OpenAI 备用", Driver: "openai", Models: []channel.Model{{ID: "gpt-realtime-translate"}}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Channels[len(v.Channels)-1].ID != "openai-2" {
		t.Fatalf("第二个 OpenAI 渠道的 ID：%s", v.Channels[len(v.Channels)-1].ID)
	}

	// 改名：ID（profile 名）不变；换协议、重名都报错。
	local = v.Channels[3].Channel
	local.Name = "家里的 Ollama"
	if v, err = s.SaveChannel(local); err != nil || v.Channels[3].ID != "ollama" {
		t.Fatalf("改名：%v %+v", err, v.Channels[3])
	}
	bad := local
	bad.Driver = "dashscope"
	if _, err := s.SaveChannel(bad); err == nil {
		t.Fatal("换协议应报错")
	}
	bad = local
	bad.Name = "阿里云百炼"
	if _, err := s.SaveChannel(bad); err == nil || !strings.Contains(err.Error(), "阿里云百炼") {
		t.Fatalf("重名应报错：%v", err)
	}
	bad = local
	bad.Models = append(bad.Models, channel.Model{ID: "x", API: "bogus"})
	if _, err := s.SaveChannel(bad); err == nil {
		t.Fatal("不支持的接口类型应报错")
	}

	// 填密钥：密钥文件里按渠道一个键，渠道文件里没有密钥。
	if v, err = s.SetChannelKey("dashscope", " sk-test "); err != nil {
		t.Fatal(err)
	}
	if st, _ := statusOf(v, "dashscope/qwen3.8-livetranslate-flash-realtime"); st.Unavailable != "" || st.Spec == nil || st.Spec.LiveTranslate == nil {
		t.Fatalf("填了密钥应可用：%+v", st)
	}
	if keys, ok, err := readKeys(keysPathFor(s.chPath)); err != nil || !ok || keys["dashscope"] != "sk-test" {
		t.Fatalf("密钥文件：%v %v %v", keys, ok, err)
	}
	if fi, _ := os.Stat(keysPathFor(s.chPath)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("密钥文件应为 0600：%v", fi.Mode())
	}
	if _, err := keyring.Get(keyringService, "dashscope-api-key"); err == nil {
		t.Fatal("密钥不应写进钥匙串")
	}
	b, err := os.ReadFile(s.chPath)
	if err != nil || strings.Contains(string(b), "sk-test") || !strings.Contains(string(b), "家里的 Ollama") {
		t.Fatalf("渠道文件：%s %v", b, err)
	}
	if fi, _ := os.Stat(s.chPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("渠道文件应为 0600：%v", fi.Mode())
	}
	chs, fresh, err := channel.Load(s.chPath)
	if err != nil || fresh || len(chs) != 5 {
		t.Fatalf("重新读出：%d %v %v", len(chs), fresh, err)
	}

	// 删渠道：连同密钥。
	if v, err = s.DeleteChannel("dashscope"); err != nil || len(v.Channels) != 4 {
		t.Fatalf("删除：%v %d", err, len(v.Channels))
	}
	if keys, _, _ := readKeys(keysPathFor(s.chPath)); keys["dashscope"] != "" {
		t.Fatal("删渠道应删掉它的密钥")
	}
}

// 渠道文件读不出来时不能改（免得把用户的文件覆盖掉），界面上看得到原因。
func TestChannelsUnavailable(t *testing.T) {
	s := newChannelService(t, nil)
	s.chPath, s.chErr = "", "坏了"
	if _, err := s.SaveChannel(channel.Channel{Name: "x", Driver: "openai"}); err == nil || !strings.Contains(err.Error(), "坏了") {
		t.Fatalf("应报渠道设置不可用：%v", err)
	}
	if v := s.Channels(); v.Error != "坏了" {
		t.Fatalf("view: %+v", v)
	}
}

// 本机接口列出全部已配模型（文本、识别、实时翻译）：App 开着时插件和外部工具按能力挑。
func TestAPIListsAllModels(t *testing.T) {
	s := newChannelService(t, channel.Defaults())
	if _, err := s.SetChannelKey("dashscope", "sk-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveChannel(channel.Channel{Name: "ollama", Driver: "openai", Endpoint: "http://127.0.0.1:11434/v1", Models: []channel.Model{{ID: "qwen3:8b"}}}); err != nil {
		t.Fatal(err)
	}
	h, err := apiHandler(s, "tok")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	// 本机接口列出全部已配模型（文本、识别、实时翻译），插件按能力挑
	if !slices.Contains(ids, "dashscope/qwen-flash") || !slices.Contains(ids, "ollama/qwen3:8b") ||
		!slices.Contains(ids, "dashscope/qwen3.8-livetranslate-flash-realtime") || !slices.Contains(ids, "dashscope/qwen-audio-3.1-asr-flash") {
		t.Fatalf("/v1/models：%v", ids)
	}
}

// 还没有密钥文件时从早期版本的钥匙串搬一次：写进文件、删掉钥匙串里的条目；之后只读文件。
func TestLoadKeysMigratesKeyring(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(keyringService, "dashscope-api-key", "sk-old"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "vox", keysFile)
	keys, err := loadKeys(path, []string{"dashscope", "openai"})
	if err != nil || len(keys) != 1 || keys["dashscope"] != "sk-old" {
		t.Fatalf("搬过来的密钥：%v %v", keys, err)
	}
	if got, ok, err := readKeys(path); err != nil || !ok || got["dashscope"] != "sk-old" {
		t.Fatalf("密钥文件：%v %v %v", got, ok, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("密钥文件应为 0600：%v", fi.Mode())
	}
	if _, err := keyring.Get(keyringService, "dashscope-api-key"); err == nil {
		t.Fatal("搬完应删掉钥匙串里的条目")
	}
	// 文件已经在：不再读钥匙串。
	if err := keyring.Set(keyringService, "openai-api-key", "sk-late"); err != nil {
		t.Fatal(err)
	}
	if keys, err := loadKeys(path, []string{"dashscope", "openai"}); err != nil || keys["openai"] != "" {
		t.Fatalf("有文件时不该再搬：%v %v", keys, err)
	}
	// 没搬到任何东西也写空文件，免得每次启动都去问钥匙串。
	empty := filepath.Join(t.TempDir(), keysFile)
	if keys, err := loadKeys(empty, []string{"gemini"}); err != nil || len(keys) != 0 {
		t.Fatalf("%v %v", keys, err)
	}
	if _, ok, _ := readKeys(empty); !ok {
		t.Fatal("应写一个空的密钥文件")
	}
	// 文件坏了报错，不覆盖。
	if err := os.WriteFile(empty, []byte("{坏"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKeys(empty, nil); err == nil {
		t.Fatal("坏文件应报错")
	}
	if b, _ := os.ReadFile(empty); string(b) != "{坏" {
		t.Fatal("坏文件不应被覆盖")
	}
}
