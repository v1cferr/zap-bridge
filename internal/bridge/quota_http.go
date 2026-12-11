package bridge

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// QuotaResetRequest is the body of POST /quota/reset.
type QuotaResetRequest struct {
	// Sender is the phone JID or LID whose usage this month is forgotten.
	Sender string `json:"sender"`
}

var monthPattern = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

// handleQuota lists the quota usage of one month: the current one, or ?month=YYYY-MM.
func (b *Bridge) handleQuota(w http.ResponseWriter, r *http.Request) {
	month := r.URL.Query().Get("month")
	if month == "" {
		month = QuotaMonth(b.Policy.now())
	} else if !monthPattern.MatchString(month) {
		writeError(w, http.StatusBadRequest, "month must be YYYY-MM")
		return
	}
	usage, err := b.Store.ListQuota(r.Context(), month)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"month": month, "sender_policy": b.senderPolicy(), "monthly_quota": b.MonthlyQuota, "usage": usage,
	})
}

// handleQuotaReset forgets a sender's usage this month, giving back the full quota.
func (b *Bridge) handleQuotaReset(w http.ResponseWriter, r *http.Request) {
	var req QuotaResetRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	raw := strings.TrimSpace(req.Sender)
	jid, err := types.ParseJID(raw)
	if err != nil || !strings.Contains(raw, "@") ||
		(jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
		writeError(w, http.StatusBadRequest, "sender must be a phone JID (…@s.whatsapp.net) or a LID (…@lid)")
		return
	}
	sender := b.CanonicalSender(r.Context(), jid).String()
	month := QuotaMonth(b.Policy.now())
	found, err := b.Store.ResetQuota(r.Context(), sender, month)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	b.Log.Info("quota reset", "sender", sender, "month", month, "found", found)
	writeJSON(w, http.StatusOK, map[string]any{"sender": sender, "month": month, "reset": found})
}

func (b *Bridge) senderPolicy() string {
	if b.SenderPolicy == "" {
		return SenderModeAllowlist
	}
	return b.SenderPolicy
}
