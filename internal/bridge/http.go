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
	// chat is not one the bridge is allowed to speak in. A dm_targets chat is
	// stored under its canonical id (key) but sent to as given.
	ctx := r.Context()
	key, dm := normalize(chat), false
	if status := b.Policy.Status(ctx, chat); !status.Active() {
		canon, ok := b.dmChat(ctx, chat)
		if !ok {
			b.Log.Warn("send refused: chat not active", "chat", redactJID(chat), "status", status.String())
			writeError(w, http.StatusForbidden, "chat is not an active group or a dm_targets entry ("+status.String()+")")
			return
		}
		key, dm, chat = canon, true, chat.ToNonAD()
	}
	if strings.TrimSpace(req.Text) == "" {
		writeError(w, http.StatusBadRequest, "text is empty")
		return
	}

	var quote *store.Message
	if req.QuoteID != "" {
		q, err := b.Store.Get(ctx, key.String(), req.QuoteID)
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
		b.Log.Error("send", "chat", redactJID(chat), "err", err)
		writeError(w, http.StatusBadGateway, "whatsapp send failed: "+err.Error())
		return
	}
	if dm {
		// Every DM send is logged, by the target's last digits only, never the text.
		b.Log.Info("sent dm", "target", redactJID(chat), "id", id)
	}
	now := time.Now().UTC()
	if err := b.Store.Save(ctx, store.Message{
		Chat: key.String(), ID: id, Sender: ownSender(b.WA.OwnJIDs()), SenderName: "zap-bridge",
		Timestamp: now, Text: req.Text, QuotedID: req.QuoteID, Kind: KindText,
	}); err != nil {
		b.Log.Error("store sent message", "chat", redactJID(key), "id", id, "err", err)
	}

	if quote != nil {
		sender, err := types.ParseJID(quote.Sender)
		if err == nil {
			err = b.WA.React(ctx, chat, sender, quote.ID, "")
		}
		if err != nil {
			b.Log.Warn("clear pending reaction", "chat", redactJID(chat), "id", quote.ID, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, SendResponse{ID: id, Timestamp: now})
}

// dmAllowed reports whether chat is a private chat listed in DMTargets, either as
// given or through its other address (the LID of a phone JID, or the phone JID of a
// LID) recorded in the local LID store. Groups and other servers never match.
func (b *Bridge) dmAllowed(ctx context.Context, chat types.JID) bool {
	_, ok := b.dmChat(ctx, chat)
	return ok
}

// dmChat reports whether chat is a private chat listed in DMTargets and returns the
// one id its messages are stored under: the phone JID when chat, one of hints (the
// alternate addresses WhatsApp sends with a message) or the LID store knows it, else
// the LID. Matching uses the same addresses, so a target listed by either form
// matches the other once it is known.
func (b *Bridge) dmChat(ctx context.Context, chat types.JID, hints ...types.JID) (types.JID, bool) {
	if len(b.DMTargets) == 0 || !isUserJID(chat) {
		return types.JID{}, false
	}
	chat = normalize(chat)
	jids := []types.JID{chat}
	for _, h := range hints {
		if isUserJID(h) {
			jids = append(jids, normalize(h))
		}
	}
	if alt := b.WA.AltJID(ctx, chat); isUserJID(alt) {
		jids = append(jids, normalize(alt))
	}
	if !b.DMTargets.Has(jids...) {
		return types.JID{}, false
	}
	for _, jid := range jids {
		if jid.Server == types.DefaultUserServer {
			return jid, true
		}
	}
	return chat, true
}

// isUserJID reports whether jid is a person's chat: a phone JID or a LID.
func isUserJID(jid types.JID) bool {
	return jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer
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

// redactChat is redactJID for a stored chat string.
func redactChat(chat string) string {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return "?"
	}
	return redactJID(jid)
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
		key, ok := b.readableChat(r.Context(), chat)
		if !ok {
			writeError(w, http.StatusForbidden, "chat is not an active group or a dm_targets entry")
			return
		}
		query.Chat = key.String()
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
	// A group that is no longer active keeps its old rows; do not serve them. Without
	// chat=, only active groups are listed: a DM is private to the owner and is served
	// only when chat= names it.
	allowed := msgs[:0]
	for _, m := range msgs {
		jid, err := types.ParseJID(m.Chat)
		if err != nil {
			continue
		}
		if query.Chat != "" && m.Chat == query.Chat || b.Policy.Status(r.Context(), jid).Active() {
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

// readableChat returns the stored id of chat when GET /messages may serve it: an
// active group, or a dm_targets chat named by either of its addresses.
func (b *Bridge) readableChat(ctx context.Context, chat types.JID) (types.JID, bool) {
	if b.Policy.Status(ctx, chat).Active() {
		return normalize(chat), true
	}
	return b.dmChat(ctx, chat)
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
