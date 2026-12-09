package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/w23x0/Vox/app/captionstyle"
	"github.com/w23x0/Vox/app/pipeline"
)

// 测试都把配置目录指到临时目录，不碰 ~/.config/vox。
func tempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "vox", "app-settings.json")
}

// 旧版 localStorage 里的设置（字段名照旧版 App.tsx 的 Settings 类型）换成后端设置；没存过的项取默认值。
func TestMigrateLegacy(t *testing.T) {
	raw := `{"listenSrc":"ja","listenDst":"zh","speakSrc":"auto","speakDst":"ja","program":"firefox","mic":"alsa_input.usb",
		"listenModel":"dashscope/livetranslate-src","overlay":{"enabled":true,"includeSpeak":true},
		"vrchat":{"enabled":true,"host":"","port":9001,"speak":true,"listen":true},"hotkeys":true}`
	st, err := migrateLegacy(raw)
	if err != nil {
		t.Fatal(err)
	}
	l, s := st.Listen, st.Speak
	if l.Kind != pipeline.Listen || l.Source != "ja" || l.Target != "zh" || l.Program != "firefox" || l.Mic != "" ||
		l.Model != "dashscope/qwen3.5-livetranslate-flash-realtime" || !l.Captions || !l.Audio {
		t.Errorf("listen = %+v（旧版预设名应换成对应的内置渠道模型）", l)
	}
	if s.Kind != pipeline.Speak || s.Source != "auto" || s.Target != "ja" || s.Mic != "alsa_input.usb" || s.Program != "" ||
		s.Model != "" || !s.Captions || !s.Audio {
		t.Errorf("speak = %+v", s)
	}
	if !st.Overlay.Enabled || !st.Overlay.IncludeSpeak || !reflect.DeepEqual(st.Overlay.Style, captionstyle.Default()) {
		t.Errorf("overlay = %+v（没存过样式时应取默认样式）", st.Overlay)
	}
	// VRChat 拆成插件后，旧的 VRChat 设置搬进插件设置（开关也保留）。
	if v := st.Plugins["vrchat"]; st.VRChat != nil || !v.Enabled || v.Values["host"] != "127.0.0.1" || v.Values["port"] != float64(9001) || v.Values["listen"] != true || v.Values["speak"] != true {
		t.Errorf("vrchat = %+v / %+v", st.VRChat, v)
	}
	if !st.Hotkeys {
		t.Error("hotkeys 应迁移过来")
	}

	// 空对象：全部取默认值。
	st, err = migrateLegacy(`{}`)
	if err != nil || !reflect.DeepEqual(st, defaultSettings()) {
		t.Errorf("空的旧设置应等于默认设置：%+v %v", st, err)
	}
	if _, err := migrateLegacy(`{`); err == nil {
		t.Error("坏 JSON 应报错")
	}
}

// 第一次启动（没有设置文件）：主窗口交来旧设置时迁移一次；之后以文件为准，再交来的旧设置被忽略。
func TestLoadSettingsMigratesOnce(t *testing.T) {
	path := tempConfig(t)
	s := &VoxService{}
	s.loadSettings()
	if !s.set.fresh {
		t.Fatal("没有设置文件时应等待迁移")
	}
	if c := s.OverlayConfig(); c.Enabled || !reflect.DeepEqual(c.Style, captionstyle.Default()) {
		t.Fatalf("应用设置前悬浮窗页面拿到的应是关着、带默认样式的设置：%+v", c)
	}
	// 旧设置为空（全新安装）：写一份默认设置，以后不再迁移。
	st, err := s.LoadSettings("")
	if err != nil || !reflect.DeepEqual(st, defaultSettings()) {
		t.Fatalf("全新安装应得到默认设置：%+v %v", st, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("应写出设置文件：%v", err)
	}
	st, err = s.LoadSettings(`{"listenDst":"ja"}`)
	if err != nil || st.Listen.Target != "zh" {
		t.Fatalf("已有设置文件时应忽略旧设置：%+v %v", st, err)
	}

	// 改流水线设置写盘，重新启动读得回来；Kind 不对的拒绝。
	cfg := st.Listen
	cfg.Program, cfg.Target, cfg.Audio = "mpv", "en", false
	if err := s.SetPipelineSettings(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPipelineSettings(pipeline.Config{Kind: "bogus"}); err == nil {
		t.Error("未知的流水线应报错")
	}
	s2 := &VoxService{}
	s2.loadSettings()
	if s2.set.fresh || !reflect.DeepEqual(s2.settings().Listen, cfg) {
		t.Fatalf("重启后读回：fresh=%v %+v", s2.set.fresh, s2.settings().Listen)
	}
}

// 设置文件损坏：用默认设置，但不当成第一次启动（免得拿旧的 localStorage 覆盖）。
func TestLoadSettingsCorrupt(t *testing.T) {
	path := tempConfig(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &VoxService{}
	s.loadSettings()
	if s.set.fresh || !reflect.DeepEqual(s.settings(), defaultSettings()) {
		t.Fatalf("损坏的文件：fresh=%v %+v", s.set.fresh, s.settings())
	}
}

// 老文件缺的字段（以后新加的设置）取默认值；Kind 被手改也纠正回来。
func TestLoadSettingsFillsDefaults(t *testing.T) {
	path := tempConfig(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"listen":{"kind":"speak","target":"ko","program":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, fresh, err := loadSettingsFile(path)
	if err != nil || fresh {
		t.Fatal(err, fresh)
	}
	if st.Listen.Kind != pipeline.Listen || st.Listen.Target != "ko" || !reflect.DeepEqual(st.Speak, defaultSettings().Speak) || !reflect.DeepEqual(st.Overlay.Style, captionstyle.Default()) {
		t.Fatalf("%+v", st)
	}
}

// 设置文件里存的是旧版预设的模型名：读出来换成对应的内置渠道模型，别的名字不动。
func TestLoadSettingsMigratesModel(t *testing.T) {
	path := tempConfig(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"listen":{"model":"openai/translate"},"speak":{"model":"ollama/my-live"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _, err := loadSettingsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Listen.Model != "openai/gpt-realtime-translate" || st.Speak.Model != "ollama/my-live" {
		t.Fatalf("listen %q speak %q", st.Listen.Model, st.Speak.Model)
	}
}

// VRChat 还在外壳里时 app-settings.json 里存的 vrchat：读的时候搬进插件设置并写回，老字段从文件里消失。
func TestVRChatSettingsMovedToPlugin(t *testing.T) {
	path := tempConfig(t)
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(`{"vrchat":{"enabled":false,"host":"10.0.0.2","port":9002,"speak":true,"listen":false},"hotkeys":true}`), 0o600)
	st, fresh, err := loadSettingsFile(path)
	if err != nil || fresh || !st.Hotkeys {
		t.Fatalf("%+v %v %v", st, fresh, err)
	}
	v := st.Plugins["vrchat"]
	if v.Enabled || v.Values["host"] != "10.0.0.2" || v.Values["port"] != float64(9002) {
		t.Fatalf("plugin settings %+v", v)
	}
	b, _ := os.ReadFile(path)
	var raw map[string]any
	json.Unmarshal(b, &raw)
	if _, ok := raw["vrchat"]; ok {
		t.Fatalf("legacy vrchat field still in file: %s", b)
	}
	// 已经有插件设置时不覆盖。
	os.WriteFile(path, []byte(`{"vrchat":{"enabled":true},"plugins":{"vrchat":{"enabled":false,"values":{"port":9100}}}}`), 0o600)
	st, _, _ = loadSettingsFile(path)
	if v := st.Plugins["vrchat"]; v.Enabled || v.Values["port"] != float64(9100) {
		t.Fatalf("existing plugin settings overwritten: %+v", v)
	}
}
