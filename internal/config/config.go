// Package config loads and validates the zap-bridge configuration file.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// WebhookURLEnv is the environment variable that overrides webhook_url from the config file.
// It lets the secret live outside the file, for example in a systemd EnvironmentFile.
const WebhookURLEnv = "ZAP_BRIDGE_WEBHOOK_URL"

// Defaults applied when the config file leaves a field empty.
const (
	DefaultPrefix = "/zap"
	DefaultListen = "127.0.0.1:8787"
)

// Config is the parsed config.toml.
type Config struct {
	// AllowedGroups lists the group JIDs (…@g.us) the bridge stores and answers in.
	AllowedGroups []string `toml:"allowed_groups"`
	// AllowedSenders lists the user JIDs allowed to trigger the bot.
	// Both phone JIDs (…@s.whatsapp.net) and LIDs (…@lid) are accepted.
	AllowedSenders []string `toml:"allowed_senders"`
	// Prefix is the command prefix that triggers the bot, matched case-insensitively.
	Prefix string `toml:"prefix"`
	// WebhookURL receives a POST for every trigger. It is a secret.
	WebhookURL string `toml:"webhook_url"`
	// Listen is the HTTP API address. It must be a loopback address.
	Listen string `toml:"listen"`
	// StateDir holds the WhatsApp session and messages.db. Defaults to the XDG state dir.
	StateDir string `toml:"state_dir"`
}

// DefaultPath returns $XDG_CONFIG_HOME/zap-bridge/config.toml, falling back to
// ~/.config/zap-bridge/config.toml.
func DefaultPath() string {
	return filepath.Join(xdgDir("XDG_CONFIG_HOME", ".config"), "zap-bridge", "config.toml")
}

// DefaultStateDir returns $XDG_STATE_HOME/zap-bridge, falling back to ~/.local/state/zap-bridge.
func DefaultStateDir() string {
	return filepath.Join(xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state")), "zap-bridge")
}

func xdgDir(env, fallback string) string {
	if dir := os.Getenv(env); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, fallback)
}

// Load reads the config file at path, applies defaults and the environment override,
// and validates the result. A missing file is not an error: `login` and `groups` must
// work before the config exists, so they get an empty config with defaults.
func Load(path string) (*Config, error) {
	cfg := &Config{}
	if _, err := toml.DecodeFile(path, cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if env := os.Getenv(WebhookURLEnv); env != "" {
		cfg.WebhookURL = env
	}
	if cfg.Prefix == "" {
		cfg.Prefix = DefaultPrefix
	}
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	cfg.Prefix = strings.TrimSpace(cfg.Prefix)
	if err := checkLoopback(cfg.Listen); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ValidateForRun checks the fields that only `run` needs.
func (c *Config) ValidateForRun() error {
	if len(c.AllowedGroups) == 0 {
		return errors.New("config: allowed_groups is empty; run `zap-bridge groups` to find the JIDs")
	}
	if c.WebhookURL == "" {
		return fmt.Errorf("config: webhook_url is empty; set it in the file or in $%s", WebhookURLEnv)
	}
	return nil
}

// checkLoopback refuses any listen address that is not on the loopback interface,
// because the HTTP API has no authentication of its own.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("config: listen %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("config: listen %q must be a loopback address (127.0.0.1, ::1 or localhost)", addr)
	}
	return nil
}
