package bridge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
	// SkipDownload only records the item, or replaces the stored message of an item
	// that is not downloaded, and saves an expired item's thumbnail; it never contacts
	// WhatsApp.
	SkipDownload bool `json:"skip_download,omitempty"`
}

// servedChat parses chat and checks it is a served group: active, or an
// owner-member group, which is reachable only when a request names it. On failure
// it has already written the error response.
func (b *Bridge) servedChat(w http.ResponseWriter, r *http.Request, raw string) (types.JID, bool) {
	chat, err := types.ParseJID(strings.TrimSpace(raw))
	if err != nil || raw == "" {
		writeError(w, http.StatusBadRequest, "chat must be a group JID")
		return types.JID{}, false
	}
	if status := b.Policy.Status(r.Context(), chat); !status.Served() {
		writeError(w, http.StatusForbidden, "chat is not a served group ("+status.String()+")")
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
	chat, ok := b.servedChat(w, r, req.Chat)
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
	// Idempotent: a downloaded item is returned as is. Failed and expired ones are
	// tried again with the posted message.
	if item.Status == store.MediaDownloaded {
		writeJSON(w, http.StatusOK, item)
		return
	}
	if req.SkipDownload {
		if item, err = b.Media.Refresh(ctx, item, msg); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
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

// DescriptionRequest is the body of POST /media/description.
type DescriptionRequest struct {
	Chat        string `json:"chat"`
	ID          string `json:"id"`
	Description string `json:"description"`
}

var mediaStatuses = map[string]bool{
	store.MediaPending: true, store.MediaDownloaded: true, store.MediaExpired: true, store.MediaFailed: true,
}

func (b *Bridge) handleMediaList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := store.MediaQuery{Limit: DefaultListLimit}
	if c := q.Get("chat"); c != "" {
		chat, ok := b.servedChat(w, r, c)
		if !ok {
			return
		}
		query.Chat = chat.String()
	}
	if s := q.Get("since"); s != "" {
		since, err := parseSince(s)
		if err != nil {
			writeError(w, http.StatusBadRequest, "since must be RFC 3339 or unix seconds")
			return
		}
		query.Since = since
	}
	if s := q.Get("status"); s != "" {
		if !mediaStatuses[s] {
			writeError(w, http.StatusBadRequest, "status must be pending, downloaded, expired or failed")
			return
		}
		query.Status = s
	}
	switch q.Get("undescribed") {
	case "", "0", "false":
	case "1", "true":
		query.Undescribed = true
	default:
		writeError(w, http.StatusBadRequest, "undescribed must be 1 or 0")
		return
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		query.Limit = min(n, MaxListLimit)
	}
	items, err := b.Store.ListMedia(r.Context(), query)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A group that is no longer active keeps its old rows; do not serve them. Without
	// chat=, only active groups are listed: an owner-member group is served only when
	// chat= names it.
	allowed := items[:0]
	for _, m := range items {
		if query.Chat != "" && m.Chat == query.Chat {
			allowed = append(allowed, m)
			continue
		}
		if jid, err := types.ParseJID(m.Chat); err == nil && b.Policy.Status(r.Context(), jid).Active() {
			allowed = append(allowed, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"media": allowed})
}

// mediaItem looks up the item named by the chat and id query parameters (or body
// fields) of a served group. On failure it has already written the error response.
func (b *Bridge) mediaItem(w http.ResponseWriter, r *http.Request, rawChat, id string) (store.Media, bool) {
	chat, ok := b.servedChat(w, r, rawChat)
	if !ok {
		return store.Media{}, false
	}
	item, err := b.Store.GetMedia(r.Context(), chat.String(), strings.TrimSpace(id))
	if errors.Is(err, store.ErrMediaNotFound) {
		writeError(w, http.StatusNotFound, "no media item with this chat and id")
		return store.Media{}, false
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return store.Media{}, false
	}
	return item, true
}

func (b *Bridge) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	item, ok := b.mediaItem(w, r, q.Get("chat"), q.Get("id"))
	if !ok {
		return
	}
	path, ctype := item.Path, item.Mime
	if item.Status == store.MediaExpired {
		ctype = "image/jpeg" // the thumbnail
	}
	if s := q.Get("frame"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n >= len(item.Frames) {
			writeError(w, http.StatusNotFound, "no such frame")
			return
		}
		path, ctype = item.Frames[n], "image/jpeg"
		if filepath.Ext(path) == ".png" {
			ctype = "image/png" // animated sticker frames
		}
	}
	if path == "" {
		writeError(w, http.StatusNotFound, "no file for this item (status "+item.Status+")")
		return
	}
	// Only ever serve files under the media directory.
	if rel, err := filepath.Rel(b.Media.Dir, path); err != nil || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		writeError(w, http.StatusForbidden, "file is outside the media directory")
		return
	}
	f, err := os.Open(path) //nolint:gosec // confined to the media dir just above
	if err != nil {
		writeError(w, http.StatusNotFound, "file missing: "+err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writeError(w, http.StatusNotFound, "file missing")
		return
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}

func (b *Bridge) handleMediaDescription(w http.ResponseWriter, r *http.Request) {
	var req DescriptionRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	item, ok := b.mediaItem(w, r, req.Chat, req.ID)
	if !ok {
		return
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		writeError(w, http.StatusBadRequest, "description is empty")
		return
	}
	shared, err := b.Store.SetDescription(r.Context(), item.Chat, item.ID, desc, time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if shared > 0 {
		b.Log.Info("description shared by file hash", "chat", item.Chat, "id", item.ID, "items", shared)
	}
	item, err = b.Store.GetMedia(r.Context(), item.Chat, item.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// RetryRequest is the body of POST /media/retry.
type RetryRequest struct {
	Chat string `json:"chat"`
	ID   string `json:"id"`
}

// handleMediaRetry downloads a failed or expired item again from its stored message.
func (b *Bridge) handleMediaRetry(w http.ResponseWriter, r *http.Request) {
	var req RetryRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	item, ok := b.mediaItem(w, r, req.Chat, req.ID)
	if !ok {
		return
	}
	if item.Status == store.MediaDownloaded {
		writeJSON(w, http.StatusOK, item)
		return
	}
	if len(item.Raw) == 0 {
		writeError(w, http.StatusConflict, ErrNoStoredMessage.Error())
		return
	}
	if !b.WA.IsConnected() {
		writeError(w, http.StatusServiceUnavailable, "whatsapp is not connected; try again later")
		return
	}
	ref, err := refOf(item)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ref.FromMe = Mentions([]string{item.Sender}, b.WA.OwnJIDs()...)
	item, err = b.Media.Download(r.Context(), ref, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// ImportRequest is the body of POST /media/import.
type ImportRequest struct {
	Chat      string          `json:"chat"`
	ID        string          `json:"id"`
	Sender    string          `json:"sender"`
	Timestamp json.RawMessage `json:"timestamp"`
	Kind      string          `json:"kind"`
	Mime      string          `json:"mime"`
	FileName  string          `json:"file_name"`
	Caption   string          `json:"caption"`
	// Path is the absolute path of the local file; it must be under import_root.
	Path string `json:"path"`
}

func (b *Bridge) handleMediaImport(w http.ResponseWriter, r *http.Request) {
	var req ImportRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if b.Media.ImportRoot == "" {
		writeError(w, http.StatusForbidden, ErrImportDisabled.Error())
		return
	}
	chat, ok := b.servedChat(w, r, req.Chat)
	if !ok {
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is empty")
		return
	}
	if !isMediaKind(req.Kind) {
		writeError(w, http.StatusBadRequest, "kind must be image, video, audio, document or sticker")
		return
	}
	sender := ""
	if s := strings.TrimSpace(req.Sender); s != "" {
		jid, err := types.ParseJID(s)
		if err != nil {
			writeError(w, http.StatusBadRequest, "sender must be a JID")
			return
		}
		sender = jid.ToNonAD().String()
	}
	ts, err := parseTimestamp(req.Timestamp)
	if err != nil {
		writeError(w, http.StatusBadRequest, "timestamp must be RFC 3339 or unix seconds")
		return
	}
	item := store.Media{
		Chat: chat.String(), ID: id, Sender: sender, Timestamp: ts.UTC(), Kind: req.Kind,
		Mime: strings.TrimSpace(req.Mime), FileName: req.FileName, Caption: req.Caption,
	}
	item, err = b.Media.Import(r.Context(), item, req.Path)
	switch {
	case errors.Is(err, ErrImportOutside):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrImportBadRequest), errors.Is(err, ErrImportNotFile):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrImportTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, "file not found")
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, item)
	}
}
