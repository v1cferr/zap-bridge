package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// NtfyTimeout bounds one notification, so a slow ntfy server never holds anything up.
const NtfyTimeout = 5 * time.Second

// Ntfy publishes notifications to an ntfy server. The topic is read from TopicFile on
// every publish and is never logged: anyone who knows it can read the notifications.
type Ntfy struct {
	// Server is the ntfy base URL, for example https://ntfy.sh.
	Server string
	// TopicFile holds the topic, for example /run/secrets/ntfy_topic.
	TopicFile string
	Client    *http.Client
}

// Publish sends one notification. It uses ntfy's JSON publishing, so the title can
// carry any UTF-8 text, and the topic stays out of the URL and out of every error.
func (n *Ntfy) Publish(ctx context.Context, title, message string) error {
	raw, err := os.ReadFile(n.TopicFile)
	if err != nil {
		var perr *os.PathError
		if errors.As(err, &perr) {
			err = perr.Err
		}
		return fmt.Errorf("read ntfy topic file: %w", err)
	}
	topic := strings.TrimSpace(string(raw))
	if topic == "" {
		return errors.New("ntfy topic file is empty")
	}
	body, err := json.Marshal(map[string]string{"topic": topic, "title": title, "message": message})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Server, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("ntfy request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "zap-bridge")
	client := n.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy post: %w", unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy returned %s", resp.Status)
	}
	return nil
}
