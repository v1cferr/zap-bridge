package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// TriggerPayload is the JSON body POSTed to the webhook when someone calls the bot.
type TriggerPayload struct {
	Chat string `json:"chat"`
	// ChatKind is ChatKindGroup or ChatKindDM (a dm_targets chat).
	ChatKind string `json:"chat_kind"`
	// GroupAccess is the group's tier: AccessOwnerAdmin, AccessOwnerMember (only
	// the owner may call there) or AccessAllowlist. Absent for a DM.
	GroupAccess string `json:"group_access,omitempty"`
	// ChatName is the group's subject, or for a DM the sender's push name.
	ChatName   string `json:"chat_name"`
	ID         string `json:"id"`
	Sender     string `json:"sender"`
	SenderName string `json:"sender_name"`
	// SenderRole is RoleOwner, RoleTrusted or RoleMember.
	SenderRole string `json:"sender_role"`
	// QuotaUsed is the member's call count this month, this call included; 0 for the
	// owner and trusted senders, who have no quota.
	QuotaUsed int       `json:"quota_used"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp"`
	// Quoted is the message the call replied to, when it replied to one.
	Quoted *QuotedPayload `json:"quoted,omitempty"`
	// Retry is 1 when the reply watchdog re-sends a call nobody answered within
	// reply_watchdog; absent on the first delivery. The rest of the payload is the
	// same as the first time, so the receiver can dedupe on chat and id.
	Retry int `json:"retry,omitempty"`
}

// QuotedPayload describes the message a trigger replied to. When the bridge stored that
// message, every field is filled from the store; otherwise only what WhatsApp embeds in
// the reply is known, and sender_name and timestamp are absent.
type QuotedPayload struct {
	ID         string    `json:"id"`
	Sender     string    `json:"sender,omitempty"`
	SenderName string    `json:"sender_name,omitempty"`
	Text       string    `json:"text,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	Timestamp  time.Time `json:"timestamp,omitzero"`
	// Media is the quoted message's media item, when the bridge stored one.
	Media *QuotedMedia `json:"media,omitempty"`
}

// QuotedMedia is the stored media of a quoted message.
type QuotedMedia struct {
	Type        string `json:"type"`
	Mime        string `json:"mime,omitempty"`
	Path        string `json:"path,omitempty"`
	Status      string `json:"status"`
	Description string `json:"description,omitempty"`
	Transcript  string `json:"transcript,omitempty"`
}

// Webhook delivers trigger payloads with retry and exponential backoff.
type Webhook struct {
	URL      string
	Client   *http.Client
	Attempts int           // total tries, including the first
	Backoff  time.Duration // wait before the second try; doubles after each failure
	Log      *slog.Logger
}

// NewWebhook returns a Webhook with production defaults: 5 tries, 2s → 4s → 8s → 16s.
func NewWebhook(url string, log *slog.Logger) *Webhook {
	return &Webhook{
		URL:      url,
		Client:   &http.Client{Timeout: 15 * time.Second},
		Attempts: 5,
		Backoff:  2 * time.Second,
		Log:      log,
	}
}

// permanentError marks a failure that retrying cannot fix (a 4xx other than 408/429).
type permanentError struct{ error }

// Send POSTs p, retrying on network errors and 5xx/408/429 responses. Every failed try
// is logged; the returned error is the last one.
func (w *Webhook) Send(ctx context.Context, p TriggerPayload) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	wait := w.Backoff
	for attempt := 1; ; attempt++ {
		err = w.post(ctx, body)
		if err == nil {
			if attempt > 1 {
				w.Log.Info("webhook delivered after retry", "id", p.ID, "attempt", attempt)
			}
			return nil
		}
		w.Log.Warn("webhook attempt failed", "id", p.ID, "attempt", attempt, "of", w.Attempts, "err", err)
		if _, ok := err.(permanentError); ok || attempt >= w.Attempts {
			w.Log.Error("webhook gave up", "id", p.ID, "chat", redactChat(p.Chat), "err", err)
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func (w *Webhook) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return permanentError{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "zap-bridge")
	resp, err := w.Client.Do(req)
	if err != nil {
		// Do not log the URL: it is the secret. url.Error includes it, so unwrap.
		return fmt.Errorf("post: %w", unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	err = fmt.Errorf("webhook returned %s", resp.Status)
	if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
		resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
		return permanentError{err}
	}
	return err
}

func unwrapURLError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("%s: %w", uerr.Op, uerr.Err)
	}
	return err
}
