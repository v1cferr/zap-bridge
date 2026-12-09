package bridge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// FetchRequest is the body of POST /media/fetch: one historical media message.
type FetchRequest struct {
	Chat   string `json:"chat"`
	ID     string `json:"id"`
	Sender string `json:"sender"`
	// Timestamp is RFC 3339 or unix seconds.
	Timestamp json.RawMessage `json:"timestamp"`
	// MessageB64 is a serialized waE2E.Message protobuf, base64 (standard or URL alphabet).
	MessageB64 string `json:"message_b64"`
}

// activeChat parses chat and checks it is an active group. On failure it has already
// written the error response.
func (b *Bridge) activeChat(w http.ResponseWriter, r *http.Request, raw string) (types.JID, bool) {
	chat, err := types.ParseJID(strings.TrimSpace(raw))
	if err != nil || raw == "" {
		writeError(w, http.StatusBadRequest, "chat must be a group JID")
		return types.JID{}, false
	}
	if status := b.Policy.Status(r.Context(), chat); !status.Active() {
		writeError(w, http.StatusForbidden, "chat is not an active group ("+status.String()+")")
		return types.JID{}, false
	}
	return normalize(chat), true
}

func (b *Bridge) handleMediaFetch(w http.ResponseWriter, r *http.Request) {
	var req FetchRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	chat, ok := b.activeChat(w, r, req.Chat)
	if !ok {
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeError(w, http.StatusBadRequest, "id is empty")
		return
	}
	sender, err := types.ParseJID(strings.TrimSpace(req.Sender))
	if err != nil {
		writeError(w, http.StatusBadRequest, "sender must be a JID")
		return
	}
	ts, err := parseTimestamp(req.Timestamp)
	if err != nil {
		writeError(w, http.StatusBadRequest, "timestamp must be RFC 3339 or unix seconds")
		return
	}
	raw, err := decodeB64(req.MessageB64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "message_b64 is not base64")
		return
	}
	msg := &waE2E.Message{}
	if err := proto.Unmarshal(raw, msg); err != nil {
		writeError(w, http.StatusBadRequest, "message_b64 is not a waE2E.Message: "+err.Error())
		return
	}
	if _, ok := mediaPart(msg); !ok {
		writeError(w, http.StatusBadRequest, "message has no media")
		return
	}

	ctx := r.Context()
	ref := MediaRef{Chat: chat, Sender: sender, ID: strings.TrimSpace(req.ID), FromMe: Mentions([]string{sender.String()}, b.WA.OwnJIDs()...)}
	item, ok, err := b.Media.Record(ctx, ref, ts, msg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "stickers are not downloaded (download_stickers = false)")
		return
	}
	// Idempotent: a downloaded or expired item is returned as is, without a download.
	if item.Status == store.MediaDownloaded || item.Status == store.MediaExpired {
		writeJSON(w, http.StatusOK, item)
		return
	}
	if !b.WA.IsConnected() {
		writeError(w, http.StatusServiceUnavailable, "whatsapp is not connected; try again later")
		return
	}
	item, err = b.Media.Download(ctx, ref, msg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func parseTimestamp(raw json.RawMessage) (time.Time, error) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return time.Unix(n, 0), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return time.Time{}, err
	}
	return parseSince(s)
}

func decodeB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if data, err := enc.DecodeString(s); err == nil && len(data) > 0 {
			return data, nil
		}
	}
	return nil, errors.New("invalid base64")
}
