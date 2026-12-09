package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 服务层：插件的启用状态和设置存进 app-settings.json，启用时按设置拉起插件进程，改设置重启它。
func TestPluginSettingsWiring(t *testing.T) {
	cfg, data := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DATA_HOME", data)
	src := filepath.Join(t.TempDir(), "echo")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "plugin.json"), []byte(`{"id":"echo","name":"回声","version":"1","exec":"run.sh",
		"settings":[{"key":"word","label":"说什么","type":"string","default":"hi"}]}`), 0o644)
	os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\necho \"$VOX_PLUGIN_SETTINGS $VOX_URL\"\nexec sleep 30\n"), 0o755)

	s := &VoxService{}
	s.loadSettings()
	defer s.closePlugins()
	v, err := s.InstallPlugin(src)
	if err != nil || len(v.Plugins) != 1 || v.Plugins[0].Enabled || v.Plugins[0].Values["word"] != "hi" {
		t.Fatalf("install: %+v %v", v, err)
	}
	if v.APIError == "" {
		t.Fatal("api is not listening in this test; the page should say plugins cannot connect")
	}
	if _, err := s.SetPluginEnabled("echo", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPluginSettings("echo", map[string]any{"word": 5}); err == nil {
		t.Fatal("wrong type accepted")
	}
	if _, err := s.SetPluginSettings("echo", map[string]any{"word": "yo"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := s.Plugins().Plugins[0].State
		if st.State == "running" && len(st.Logs) > 0 && strings.Contains(st.Logs[0], `{"word":"yo"} http://127.0.0.1:8080`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 重新读设置文件：启用状态和设置都在。
	again := &VoxService{}
	again.loadSettings()
	if st := again.settings().Plugins["echo"]; !st.Enabled || st.Values["word"] != "yo" {
		t.Fatalf("saved %+v", st)
	}
	if _, err := s.RemovePlugin("echo"); err != nil {
		t.Fatal(err)
	}
	if v := s.Plugins(); len(v.Plugins) != 0 {
		t.Fatalf("after remove %+v", v.Plugins)
	}
	if _, ok := s.settings().Plugins["echo"]; ok {
		t.Fatal("settings kept after remove")
	}
}
