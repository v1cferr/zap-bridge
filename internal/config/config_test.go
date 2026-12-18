package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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
	t.Setenv(WhisperModelEnv, "")
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prefix != DefaultPrefix || cfg.Listen != DefaultListen || cfg.StateDir == "" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.MediaMaxMB != 64 || cfg.MediaMaxBytes() != 64<<20 || !cfg.StickersEnabled() ||
		cfg.TranscribeLanguage != "pt" || cfg.VideoFrames != 4 || cfg.WhisperModel != "" {
		t.Fatalf("media defaults not applied: %+v", cfg)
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

func TestGroupPolicy(t *testing.T) {
	t.Setenv(WebhookURLEnv, "https://env.example/hook")
	cfg, err := Load(writeConfig(t, `allowed_groups = ["120363000000000000@g.us"]`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GroupPolicy != PolicyAllowlist || cfg.RefusalText != DefaultRefusalText {
		t.Fatalf("an old config must keep the allowlist policy and get the default refusal: %+v", cfg)
	}

	cfg, err = Load(writeConfig(t, `
group_policy = "owner_admin"
owner = ["5511999999999@s.whatsapp.net", "123@lid"]
refusal_text = "nope"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GroupPolicy != PolicyOwnerAdmin || len(cfg.Owner) != 2 || cfg.RefusalText != "nope" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatalf("owner_admin needs no allowed_groups: %v", err)
	}

	cfg, err = Load(writeConfig(t, `group_policy = "owner_admin"`))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateForRun(); err == nil {
		t.Fatal("owner_admin without owner must not validate for run")
	}

	if _, err := Load(writeConfig(t, `group_policy = "everyone"`)); err == nil {
		t.Fatal("an unknown group_policy must be rejected")
	}
}

func TestMediaConfig(t *testing.T) {
	t.Setenv(WhisperModelEnv, "")
	path := writeConfig(t, `
media_max_mb = 16
download_stickers = false
whisper_model = "/models/ggml-small.bin"
transcribe_language = "auto"
video_frames = 6
import_root = "/home/me/zapfast"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MediaMaxBytes() != 16<<20 || cfg.StickersEnabled() || cfg.WhisperModel != "/models/ggml-small.bin" ||
		cfg.TranscribeLanguage != "auto" || cfg.VideoFrames != 6 || cfg.ImportRoot != "/home/me/zapfast" {
		t.Fatalf("unexpected media config: %+v", cfg)
	}
	t.Setenv(WhisperModelEnv, "/env/model.bin")
	if cfg, err = Load(path); err != nil || cfg.WhisperModel != "/env/model.bin" {
		t.Fatalf("env must override whisper_model: %v %+v", err, cfg)
	}
	if _, err := Load(writeConfig(t, "video_frames = 100\n")); err == nil {
		t.Fatal("video_frames = 100 must be refused")
	}
}

func TestSenderPolicy(t *testing.T) {
	cfg, err := Load(writeConfig(t, `allowed_groups = ["120363000000000000@g.us"]`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SenderPolicy != SenderPolicyAllowlist || cfg.MonthlyQuota != DefaultMonthlyQuota ||
		cfg.QuotaText != "Você já usou suas 10 chamadas do mês. O limite volta no dia 1." ||
		cfg.NtfyTopicFile != "" || cfg.NtfyServer != DefaultNtfyServer {
		t.Fatalf("an old config must keep the allowlist sender policy and get the defaults: %+v", cfg)
	}

	cfg, err = Load(writeConfig(t, `
sender_policy = "members"
monthly_quota = 3
ntfy_topic_file = "/run/secrets/ntfy_topic"
ntfy_server = "https://ntfy.example/"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SenderPolicy != SenderPolicyMembers || cfg.MonthlyQuota != 3 ||
		cfg.QuotaText != "Você já usou suas 3 chamadas do mês. O limite volta no dia 1." ||
		cfg.NtfyTopicFile != "/run/secrets/ntfy_topic" || cfg.NtfyServer != "https://ntfy.example" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	if cfg, err = Load(writeConfig(t, "quota_text = \"chega\"\n")); err != nil || cfg.QuotaText != "chega" {
		t.Fatalf("quota_text must be kept: %v %+v", err, cfg)
	}
	if _, err := Load(writeConfig(t, `sender_policy = "everyone"`)); err == nil {
		t.Fatal("an unknown sender_policy must be rejected")
	}
	if _, err := Load(writeConfig(t, "monthly_quota = -1\n")); err == nil {
		t.Fatal("a negative monthly_quota must be rejected")
	}
}

func TestOwnerOnlyRefusal(t *testing.T) {
	for body, want := range map[string]string{
		"": DefaultOwnerOnlyRefusalText,
		`owner_only_refusal_text = "só o dono"` + "\n": "só o dono",
		`owner_only_refusal_text = ""` + "\n":          "nope",
	} {
		cfg, err := Load(writeConfig(t, `refusal_text = "nope"`+"\n"+body))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.OwnerOnlyRefusal(); got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

func TestReplyTrigger(t *testing.T) {
	for body, want := range map[string]bool{
		"":                        true,
		"reply_trigger = true\n":  true,
		"reply_trigger = false\n": false,
	} {
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ReplyTriggerEnabled(); got != want {
			t.Errorf("%q: reply trigger %v, want %v", body, got, want)
		}
	}
}

func TestDMTargets(t *testing.T) {
	cfg, err := Load(writeConfig(t, `owner = ["5511999999999@s.whatsapp.net"]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DMTargets) != 0 {
		t.Fatalf("dm_targets must default to empty, and the owner must not imply one: %v", cfg.DMTargets)
	}

	cfg, err = Load(writeConfig(t, `dm_targets = [
  " 5511999999999@s.whatsapp.net ",
  "123456789012345@lid",
  "5511999999999@s.whatsapp.net",
]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"5511999999999@s.whatsapp.net", "123456789012345@lid"}
	if len(cfg.DMTargets) != len(want) || cfg.DMTargets[0] != want[0] || cfg.DMTargets[1] != want[1] {
		t.Fatalf("dm_targets must be trimmed and deduplicated: %q", cfg.DMTargets)
	}

	for _, bad := range []string{
		"120363000000000000@g.us",
		"status@broadcast",
		"120363000000000000@newsletter",
		"5511999999999",
		"@s.whatsapp.net",
		"5511999999999:3@s.whatsapp.net",
		"5511999999999@s.whatsapp.net.evil",
		"+5511999999999@s.whatsapp.net",
		"alice@lid",
		"",
	} {
		if _, err := Load(writeConfig(t, `dm_targets = ["`+bad+`"]`)); err == nil {
			t.Errorf("dm_targets entry %q must be rejected", bad)
		}
	}
}

func TestReplyWatchdog(t *testing.T) {
	t.Setenv(WebhookURLEnv, "")
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReplyWatchdogTimeout != 0 || cfg.WatchdogText != DefaultWatchdogText {
		t.Fatalf("watchdog must be off by default with the default text: %+v", cfg)
	}
	for raw, want := range map[string]time.Duration{`""`: 0, `"0"`: 0, `"0s"`: 0, `"3m"`: 3 * time.Minute, `" 90s "`: 90 * time.Second} {
		cfg, err := Load(writeConfig(t, "reply_watchdog = "+raw+"\nwatchdog_text = \"oops\"\n"))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if cfg.ReplyWatchdogTimeout != want || cfg.WatchdogText != "oops" {
			t.Fatalf("%s: got %s %q", raw, cfg.ReplyWatchdogTimeout, cfg.WatchdogText)
		}
	}
	for _, raw := range []string{`"3"`, `"soon"`, `"10s"`, `"-3m"`} {
		if _, err := Load(writeConfig(t, "reply_watchdog = "+raw+"\n")); err == nil {
			t.Fatalf("reply_watchdog = %s must be refused", raw)
		}
	}
}
