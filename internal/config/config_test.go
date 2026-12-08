package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv(WebhookURLEnv, "")
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prefix != DefaultPrefix || cfg.Listen != DefaultListen || cfg.StateDir == "" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if err := cfg.ValidateForRun(); err == nil {
		t.Fatal("empty config must not validate for run")
	}
}

func TestLoadFileAndEnvOverride(t *testing.T) {
	path := writeConfig(t, `
allowed_groups = ["120363000000000000@g.us"]
allowed_senders = ["5511999999999@s.whatsapp.net", "123456789012345@lid"]
prefix = "/bot"
webhook_url = "https://file.example/hook"
`)
	t.Setenv(WebhookURLEnv, "https://env.example/hook")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebhookURL != "https://env.example/hook" {
		t.Fatalf("env must override webhook_url, got %q", cfg.WebhookURL)
	}
	if cfg.Prefix != "/bot" || len(cfg.AllowedSenders) != 2 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
}

func TestListenMustBeLoopback(t *testing.T) {
	t.Setenv(WebhookURLEnv, "")
	for addr, ok := range map[string]bool{
		"127.0.0.1:8787": true,
		"[::1]:8787":     true,
		"localhost:8787": true,
		"0.0.0.0:8787":   false,
		":8787":          false,
		"192.168.0.2:80": false,
	} {
		_, err := Load(writeConfig(t, `listen = "`+addr+`"`))
		if (err == nil) != ok {
			t.Errorf("listen %q: ok=%v, err=%v", addr, ok, err)
		}
	}
}
