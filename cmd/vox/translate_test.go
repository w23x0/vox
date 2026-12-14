package main

import (
	"bytes"
	"context"
	"github.com/w23x0/Vox/gateway/captiongw"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollaborationURL(t *testing.T) {
	for _, url := range []string{"wss://node.example/v1/node", "ws://127.0.0.1:8080/v1/node", "ws://[::1]/v1/node", "ws://localhost"} {
		if err := collaborationURL(url); err != nil {
			t.Errorf("%q: %v", url, err)
		}
	}
	for _, url := range []string{"", "wss:///", "http://localhost", "ws://node.example", "ws://localhost.example", "ws://192.168.1.1", "wss://user:pass@example.org", "wss://example.org/?key=x"} {
		if err := collaborationURL(url); err == nil {
			t.Errorf("accepted %q", url)
		}
	}
}

func TestSeparateTranslationConfig(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "fake-key")
	t.Setenv("VOX_DASHSCOPE_ENDPOINT", "")
	cfg, _, err := loadGatewayConfig("", false)
	if err != nil || len(cfg) != 1 || len(cfg[0].Profiles) != 1 || cfg[0].Profiles["echo"].Driver != "echo" {
		t.Fatalf("gateway inherited service profiles: %v", err)
	}
	valid := `{"profiles":{"live":{"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"http://127.0.0.1:12345"}}},"policy":{"max_concurrent":2,"max_session_seconds":20,"max_calls_per_token":1,"max_audio_seconds_per_token":60,"service":["live"]}}`
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	file := filepath.Join(t.TempDir(), "translation.json")
	for _, s := range []string{valid, valid + "{}", strings.Replace(valid, "max_calls_per_token", "fake-key", 1), strings.Replace(valid, "dashscope", "missing-driver", 1)} {
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		translator, e, err := loadTranslation(file, new(captiongw.Server), logger)
		if s == valid {
			if err != nil || translator == nil {
				t.Fatalf("config: %v", err)
			}
			e.Shutdown(context.Background())
		} else if err == nil || strings.Contains(err.Error(), "fake-key") {
			t.Fatal("invalid config accepted or secret in error")
		}
	}
	if strings.Contains(log.String(), "fake-key") {
		t.Fatal("secret in log")
	}
}
