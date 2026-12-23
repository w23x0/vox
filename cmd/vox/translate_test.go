package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSeparateTranslationConfig(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "fake-key")
	t.Setenv("VOX_DASHSCOPE_ENDPOINT", "")
	cfg, _, err := loadGatewayConfig("", false)
	if err != nil || len(cfg) != 1 || len(cfg[0].Profiles) != 1 || cfg[0].Profiles["echo"].Driver != "echo" {
		t.Fatalf("gateway inherited service profiles: %v", err)
	}
	valid := `{"profiles":{"live":{"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime","endpoint":"http://127.0.0.1:12345"}}},"policy":{"max_concurrent":2,"max_session_seconds":20,"max_calls_per_device":1,"max_audio_seconds_per_device":60,"service":["live"]}}`
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	file := filepath.Join(t.TempDir(), "translation.json")
	for _, s := range []string{valid, valid + "{}", strings.Replace(valid, "max_calls_per_device", "fake-key", 1), strings.Replace(valid, "dashscope", "missing-driver", 1)} {
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		translator, e, err := loadTranslation(file, logger)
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
