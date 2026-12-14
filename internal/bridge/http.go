package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// Limits for GET /messages.
const (
	DefaultListLimit = 50
	MaxListLimit     = 500
)

// SendRequest is the body of POST /send.
type SendRequest struct {
	Chat    string `json:"chat"`
	Text    string `json:"text"`
	QuoteID string `json:"quote_id,omitempty"`
}

// SendResponse is the reply to a successful POST /send.
type SendResponse struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
}

// Handler returns the HTTP API. It has no authentication: bind it to loopback only.
func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /send", b.handleSend)
	mux.HandleFunc("GET /messages", b.handleMessages)
	mux.HandleFunc("GET /healthz", b.handleHealth)
	mux.HandleFunc("GET /quota", b.handleQuota)
	mux.HandleFunc("POST /quota/reset", b.handleQuotaReset)
	if b.Media != nil {
		mux.HandleFunc("POST /media/fetch", b.handleMediaFetch)
		mux.HandleFunc("POST /media/retry", b.handleMediaRetry)
		mux.HandleFunc("POST /media/import", b.handleMediaImport)
		mux.HandleFunc("GET /media", b.handleMediaList)
		mux.HandleFunc("GET /media/file", b.handleMediaFile)
		mux.HandleFunc("POST /media/description", b.handleMediaDescription)
	}
	return mux
}

func (b *Bridge) handleSend(w http.ResponseWriter, r *http.Request) {
	var req SendRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	chat, err := types.ParseJID(strings.TrimSpace(req.Chat))
	if err != nil || req.Chat == "" {
		writeError(w, http.StatusBadRequest, "chat must be a group JID or a dm_targets JID")
		return
	}
	// The chat check comes first: nothing else about the request matters if the
	// chat is not one the bridge is allowed to speak in.
	dm := false
	if status := b.Policy.Status(r.Context(), chat); !status.Active() {
		if !b.dmAllowed(r.Context(), chat) {
			b.Log.Warn("send refused: chat not active", "chat", redactJID(chat), "status", status.String())
			writeError(w, http.StatusForbidden, "chat is not an active group or a dm_targets entry ("+status.String()+")")
			return
		}
		dm, chat = true, chat.ToNonAD()
	}
	if strings.TrimSpace(req.Text) == "" {
		writeError(w, http.StatusBadRequest, "text is empty")
		return
	}
	if dm {
		b.sendDM(w, r, chat, req)
		return
	}

	ctx := r.Context()
	var quote *store.Message
	if req.QuoteID != "" {
		q, err := b.Store.Get(ctx, chat.String(), req.QuoteID)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "quote_id is not a stored message of this chat")
			return
		} else if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		quote = &q
	}

	id, err := b.WA.SendText(ctx, chat, req.Text, quote)
	if err != nil {
		b.Log.Error("send", "chat", chat.String(), "err", err)
		writeError(w, http.StatusBadGateway, "whatsapp send failed: "+err.Error())
		return
	}
	now := time.Now().UTC()
	if err := b.Store.Save(ctx, store.Message{
		Chat: chat.String(), ID: id, Sender: ownSender(b.WA.OwnJIDs()), SenderName: "zap-bridge",
		Timestamp: now, Text: req.Text, QuotedID: req.QuoteID, Kind: KindText,
	}); err != nil {
		b.Log.Error("store sent message", "chat", chat.String(), "id", id, "err", err)
	}

	if quote != nil {
		sender, err := types.ParseJID(quote.Sender)
		if err == nil {
			err = b.WA.React(ctx, chat, sender, quote.ID, "")
		}
		if err != nil {
			b.Log.Warn("clear pending reaction", "chat", chat.String(), "id", quote.ID, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, SendResponse{ID: id, Timestamp: now})
}

// dmAllowed reports whether chat is a private chat listed in DMTargets, either as
// given or through its other address (the LID of a phone JID, or the phone JID of a
// LID) recorded in the local LID store. Groups and other servers never match.
func (b *Bridge) dmAllowed(ctx context.Context, chat types.JID) bool {
	if len(b.DMTargets) == 0 || (chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer) {
		return false
	}
	if b.DMTargets.Has(chat) {
		return true
	}
	alt := b.WA.AltJID(ctx, chat.ToNonAD())
	if alt.Server != types.DefaultUserServer && alt.Server != types.HiddenUserServer {
		return false
	}
	return b.DMTargets.Has(alt)
}

// sendDM sends text to a dm_targets chat. Direct messages are not stored (inbound
// ones never are, so there is nothing to quote and no reaction to clear), and the
// log names the target only by its last digits, never the text.
func (b *Bridge) sendDM(w http.ResponseWriter, r *http.Request, chat types.JID, req SendRequest) {
	if req.QuoteID != "" {
		writeError(w, http.StatusBadRequest, "quote_id is not supported for direct messages")
		return
	}
	id, err := b.WA.SendText(r.Context(), chat, req.Text, nil)
	if err != nil {
		b.Log.Error("send dm", "target", redactJID(chat), "err", err)
		writeError(w, http.StatusBadGateway, "whatsapp send failed: "+err.Error())
		return
	}
	b.Log.Info("sent dm", "target", redactJID(chat), "id", id)
	writeJSON(w, http.StatusOK, SendResponse{ID: id, Timestamp: time.Now().UTC()})
}

// redactJID keeps group JIDs whole and shortens a user JID to its last 4 digits, so
// logs do not hold phone numbers.
func redactJID(jid types.JID) string {
	if jid.Server == types.GroupServer {
		return jid.String()
	}
	user := jid.User
	if len(user) > 4 {
		user = "…" + user[len(user)-4:]
	}
	return user + "@" + jid.Server
}

func (b *Bridge) handleMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := store.ListQuery{Chat: strings.TrimSpace(q.Get("chat")), Limit: DefaultListLimit}
	if query.Chat != "" {
		chat, err := types.ParseJID(query.Chat)
		if err != nil {
			writeError(w, http.StatusBadRequest, "chat must be a JID")
			return
		}
		if status := b.Policy.Status(r.Context(), chat); !status.Active() {
			writeError(w, http.StatusForbidden, "chat is not an active group ("+status.String()+")")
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
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		query.Limit = min(n, MaxListLimit)
	}
	msgs, err := b.Store.List(r.Context(), query)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A group that is no longer active keeps its old rows; do not serve them.
	allowed := msgs[:0]
	for _, m := range msgs {
		if jid, err := types.ParseJID(m.Chat); err == nil && b.Policy.Status(r.Context(), jid).Active() {
			allowed = append(allowed, m)
		}
	}
	msgs = allowed
	if b.Media != nil {
		for i := range msgs {
			if !isMediaKind(msgs[i].Kind) {
				continue
			}
			if item, err := b.Store.GetMedia(r.Context(), msgs[i].Chat, msgs[i].ID); err == nil {
				msgs[i].Media = item.Summary()
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (b *Bridge) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connected": b.WA.IsConnected()})
}

func parseSince(s string) (time.Time, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	return time.Parse(time.RFC3339, s)
}

func ownSender(own []types.JID) string {
	for _, jid := range own {
		if !jid.IsEmpty() {
			return jid.ToNonAD().String()
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
