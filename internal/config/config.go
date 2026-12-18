// Package config loads and validates the zap-bridge configuration file.
package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// WebhookURLEnv is the environment variable that overrides webhook_url from the config file.
// It lets the secret live outside the file, for example in a systemd EnvironmentFile.
const WebhookURLEnv = "ZAP_BRIDGE_WEBHOOK_URL"

// WhisperModelEnv overrides whisper_model from the config file, so a NixOS or
// home-manager module can set the model path without writing config.toml.
const WhisperModelEnv = "ZAP_BRIDGE_WHISPER_MODEL"

// Defaults applied when the config file leaves a field empty.
const (
	DefaultPrefix = "/zap"
	DefaultListen = "127.0.0.1:8787"
	// DefaultRefusalText is the reply to a call in a group the bridge does not serve.
	DefaultRefusalText = "Só funciono em grupos em que o Victor é admin."
	// DefaultOwnerOnlyRefusalText is the reply to a call by anyone but the owner in an
	// owner-member group.
	DefaultOwnerOnlyRefusalText = "Aqui só o Victor pode me chamar."
	// DefaultMediaMaxMB is the largest media file downloaded, in megabytes.
	DefaultMediaMaxMB = 64
	// DefaultTranscribeLanguage is the whisper language for audio transcripts.
	DefaultTranscribeLanguage = "pt"
	// DefaultVideoFrames is how many frames are extracted from each video.
	DefaultVideoFrames = 4
	// DefaultMonthlyQuota is how many calls a member may make per month under
	// SenderPolicyMembers.
	DefaultMonthlyQuota = 10
	// DefaultQuotaTextFormat is the reply to a member over the quota; %d is the quota.
	DefaultQuotaTextFormat = "Você já usou suas %d chamadas do mês. O limite volta no dia 1."
	// DefaultNtfyServer is the ntfy server that receives the call notifications.
	DefaultNtfyServer = "https://ntfy.sh"
	// DefaultWatchdogText is the reply, quoting the call, when the bot did not answer a
	// call within two reply_watchdog timeouts.
	DefaultWatchdogText = "Demorei aqui e não consegui responder. Manda de novo, por favor?"
	// MinReplyWatchdog is the shortest reply_watchdog accepted: a shorter one would
	// re-send runs that are only slow, and post apologies on top of real answers.
	MinReplyWatchdog = 30 * time.Second
)

// Sender policies: who may call the bot in an active group.
const (
	// SenderPolicyAllowlist lets only the owner and allowed_senders call the bot.
	SenderPolicyAllowlist = "allowlist"
	// SenderPolicyMembers lets any member of an active group call the bot, with a
	// monthly quota for everyone who is neither the owner nor in allowed_senders.
	SenderPolicyMembers = "members"
)

// Group policies: how the bridge decides which groups it serves.
const (
	// PolicyAllowlist serves exactly the groups in allowed_groups.
	PolicyAllowlist = "allowlist"
	// PolicyOwnerAdmin serves every group the bot is in where an owner is an admin,
	// plus the groups in allowed_groups.
	PolicyOwnerAdmin = "owner_admin"
)

// Config is the parsed config.toml.
type Config struct {
	// GroupPolicy is PolicyAllowlist (the default) or PolicyOwnerAdmin.
	GroupPolicy string `toml:"group_policy"`
	// Owner lists the owner's JIDs, both the phone JID and the LID of one person.
	// Used by PolicyOwnerAdmin.
	Owner []string `toml:"owner"`
	// OwnerMemberGroups also serves, under PolicyOwnerAdmin, the groups where an owner
	// is a member but not an admin: stored in full, but only the owner may call the
	// bot there, and their rows are read only with chat=. Off by default.
	OwnerMemberGroups bool `toml:"owner_member_groups"`
	// AllowedGroups lists the group JIDs (…@g.us) the bridge stores and answers in.
	// Under PolicyOwnerAdmin they are served on top of the owner-admin groups.
	AllowedGroups []string `toml:"allowed_groups"`
	// RefusalText is the reply to a call in a group that is not served (PolicyOwnerAdmin).
	RefusalText string `toml:"refusal_text"`
	// OwnerOnlyRefusalText is the reply to a call by anyone but the owner in an
	// owner-member group. Nil (unset) means DefaultOwnerOnlyRefusalText and an empty
	// string means RefusalText; read it through OwnerOnlyRefusal.
	OwnerOnlyRefusalText *string `toml:"owner_only_refusal_text"`
	// AllowedSenders lists the user JIDs allowed to trigger the bot.
	// Both phone JIDs (…@s.whatsapp.net) and LIDs (…@lid) are accepted. Under
	// SenderPolicyMembers they are the trusted senders: no quota, but notified.
	AllowedSenders []string `toml:"allowed_senders"`
	// DMTargets lists the private chats POST /send may write to, besides active
	// groups: phone JIDs (…@s.whatsapp.net) and LIDs (…@lid). Empty by default; the
	// owner is not implied. Load normalizes and validates every entry.
	DMTargets []string `toml:"dm_targets"`
	// SenderPolicy is SenderPolicyAllowlist (the default) or SenderPolicyMembers.
	SenderPolicy string `toml:"sender_policy"`
	// MonthlyQuota is how many calls a member may make per calendar month
	// (America/Sao_Paulo) under SenderPolicyMembers.
	MonthlyQuota int `toml:"monthly_quota"`
	// QuotaText is the reply, sent once a month, to a member over the quota.
	QuotaText string `toml:"quota_text"`
	// NtfyTopicFile is the path of a file holding the ntfy topic (a secret, never
	// logged). Empty disables the notifications.
	NtfyTopicFile string `toml:"ntfy_topic_file"`
	// NtfyServer is the ntfy server URL.
	NtfyServer string `toml:"ntfy_server"`
	// ReplyWatchdog is how long a call may wait for a POST /send quoting it before
	// the webhook is sent again, as a Go duration ("3m"). Empty or "0" (the default)
	// disables the watchdog. Load parses it into ReplyWatchdogTimeout.
	ReplyWatchdog string `toml:"reply_watchdog"`
	// ReplyWatchdogTimeout is ReplyWatchdog parsed; 0 when the watchdog is off.
	ReplyWatchdogTimeout time.Duration `toml:"-"`
	// WatchdogText is the reply, quoting the call, when the retry got no answer either.
	WatchdogText string `toml:"watchdog_text"`
	// Prefix is the command prefix that triggers the bot, matched case-insensitively.
	Prefix string `toml:"prefix"`
	// ReplyTrigger makes a reply quoting one of the bot's messages call the bot. Nil
	// (unset) means true; read it through ReplyTriggerEnabled.
	ReplyTrigger *bool `toml:"reply_trigger"`
	// WebhookURL receives a POST for every trigger. It is a secret.
	WebhookURL string `toml:"webhook_url"`
	// Listen is the HTTP API address. It must be a loopback address.
	Listen string `toml:"listen"`
	// StateDir holds the WhatsApp session and messages.db. Defaults to the XDG state dir.
	StateDir string `toml:"state_dir"`

	// MediaMaxMB is the largest media file downloaded, in megabytes.
	MediaMaxMB int `toml:"media_max_mb"`
	// DownloadStickers records and downloads stickers like other media. Nil (unset)
	// means true; read it through StickersEnabled.
	DownloadStickers *bool `toml:"download_stickers"`
	// WhisperModel is the path of a whisper.cpp ggml model. Empty disables transcripts.
	WhisperModel string `toml:"whisper_model"`
	// TranscribeLanguage is the whisper language code ("pt", "en", "auto", ...).
	TranscribeLanguage string `toml:"transcribe_language"`
	// VideoFrames is how many evenly spaced frames are extracted from each video.
	VideoFrames int `toml:"video_frames"`
	// ImportRoot is the only directory POST /media/import may copy files from. Empty
	// (the default) disables imports.
	ImportRoot string `toml:"import_root"`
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
	if env := os.Getenv(WhisperModelEnv); env != "" {
		cfg.WhisperModel = env
	}
	if cfg.Prefix == "" {
		cfg.Prefix = DefaultPrefix
	}
	if cfg.MediaMaxMB == 0 {
		cfg.MediaMaxMB = DefaultMediaMaxMB
	}
	if cfg.TranscribeLanguage == "" {
		cfg.TranscribeLanguage = DefaultTranscribeLanguage
	}
	if cfg.VideoFrames == 0 {
		cfg.VideoFrames = DefaultVideoFrames
	}
	if cfg.MediaMaxMB < 0 || cfg.VideoFrames < 0 || cfg.VideoFrames > 32 {
		return nil, errors.New("config: media_max_mb must be positive and video_frames between 1 and 32")
	}
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	if cfg.RefusalText == "" {
		cfg.RefusalText = DefaultRefusalText
	}
	if cfg.MonthlyQuota == 0 {
		cfg.MonthlyQuota = DefaultMonthlyQuota
	}
	if cfg.MonthlyQuota < 0 {
		return nil, errors.New("config: monthly_quota must be positive")
	}
	if cfg.QuotaText == "" {
		cfg.QuotaText = fmt.Sprintf(DefaultQuotaTextFormat, cfg.MonthlyQuota)
	}
	cfg.NtfyTopicFile = strings.TrimSpace(cfg.NtfyTopicFile)
	cfg.NtfyServer = strings.TrimRight(strings.TrimSpace(cfg.NtfyServer), "/")
	if cfg.NtfyServer == "" {
		cfg.NtfyServer = DefaultNtfyServer
	}
	timeout, err := parseWatchdog(cfg.ReplyWatchdog)
	if err != nil {
		return nil, err
	}
	cfg.ReplyWatchdogTimeout = timeout
	if strings.TrimSpace(cfg.WatchdogText) == "" {
		cfg.WatchdogText = DefaultWatchdogText
	}
	cfg.SenderPolicy = strings.TrimSpace(cfg.SenderPolicy)
	switch cfg.SenderPolicy {
	case "":
		cfg.SenderPolicy = SenderPolicyAllowlist
	case SenderPolicyAllowlist, SenderPolicyMembers:
	default:
		return nil, fmt.Errorf("config: sender_policy %q must be %q or %q", cfg.SenderPolicy, SenderPolicyAllowlist, SenderPolicyMembers)
	}
	cfg.Prefix = strings.TrimSpace(cfg.Prefix)
	cfg.GroupPolicy = strings.TrimSpace(cfg.GroupPolicy)
	switch cfg.GroupPolicy {
	case "":
		cfg.GroupPolicy = PolicyAllowlist
	case PolicyAllowlist, PolicyOwnerAdmin:
	default:
		return nil, fmt.Errorf("config: group_policy %q must be %q or %q", cfg.GroupPolicy, PolicyAllowlist, PolicyOwnerAdmin)
	}
	targets, err := parseDMTargets(cfg.DMTargets)
	if err != nil {
		return nil, err
	}
	cfg.DMTargets = targets
	if err := checkLoopback(cfg.Listen); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ValidateForRun checks the fields that only `run` needs.
func (c *Config) ValidateForRun() error {
	switch c.GroupPolicy {
	case PolicyOwnerAdmin:
		if len(c.Owner) == 0 {
			return errors.New("config: group_policy is owner_admin but owner is empty")
		}
	default:
		if len(c.AllowedGroups) == 0 {
			return errors.New("config: allowed_groups is empty; run `zap-bridge groups` to find the JIDs")
		}
	}
	if c.WebhookURL == "" {
		return fmt.Errorf("config: webhook_url is empty; set it in the file or in $%s", WebhookURLEnv)
	}
	return nil
}

// parseWatchdog parses reply_watchdog: empty or a zero duration turns the watchdog
// off; anything else must be a Go duration of at least MinReplyWatchdog.
func parseWatchdog(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("config: reply_watchdog %q must be a duration such as \"3m\": %w", raw, err)
	}
	if d == 0 {
		return 0, nil
	}
	if d < MinReplyWatchdog {
		return 0, fmt.Errorf("config: reply_watchdog %q must be 0 (off) or at least %s", raw, MinReplyWatchdog)
	}
	return d, nil
}

// parseDMTargets validates dm_targets and returns each entry in canonical form
// (user@server, no device). Only plain user JIDs are accepted: a phone JID
// (digits@s.whatsapp.net) or a LID (digits@lid). Groups, newsletters, broadcasts and
// device-specific JIDs are refused, so a typo cannot open a chat nobody meant to list.
func parseDMTargets(entries []string) ([]string, error) {
	out := make([]string, 0, len(entries))
	seen := map[string]bool{}
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		user, server, ok := strings.Cut(entry, "@")
		if !ok || user == "" || !isDigits(user) {
			return nil, fmt.Errorf("config: dm_targets entry %q must be digits@s.whatsapp.net or digits@lid", raw)
		}
		if server != "s.whatsapp.net" && server != "lid" {
			return nil, fmt.Errorf("config: dm_targets entry %q is not a private chat; only phone JIDs (@s.whatsapp.net) and LIDs (@lid) are accepted", raw)
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out, nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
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

// StickersEnabled reports whether stickers are recorded and downloaded (default true).
func (c *Config) StickersEnabled() bool { return c.DownloadStickers == nil || *c.DownloadStickers }

// ReplyTriggerEnabled reports whether a reply to the bot calls it (default true).
func (c *Config) ReplyTriggerEnabled() bool { return c.ReplyTrigger == nil || *c.ReplyTrigger }

// OwnerOnlyRefusal returns the refusal for an owner-member group: owner_only_refusal_text,
// its default when unset, or refusal_text when it is set to "".
func (c *Config) OwnerOnlyRefusal() string {
	switch {
	case c.OwnerOnlyRefusalText == nil:
		return DefaultOwnerOnlyRefusalText
	case *c.OwnerOnlyRefusalText == "":
		return c.RefusalText
	}
	return *c.OwnerOnlyRefusalText
}

// MediaMaxBytes returns media_max_mb in bytes.
func (c *Config) MediaMaxBytes() int64 { return int64(c.MediaMaxMB) << 20 }
