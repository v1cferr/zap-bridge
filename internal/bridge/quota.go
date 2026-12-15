package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // the quota month is in America/Sao_Paulo, also where no zoneinfo is installed

	"go.mau.fi/whatsmeow/types"
)

// Sender policies. They match the sender_policy config values.
const (
	// SenderModeAllowlist lets only Senders call the bot.
	SenderModeAllowlist = "allowlist"
	// SenderModeMembers lets any member of an active group call the bot. Members who
	// are neither the owner nor in Senders have a monthly quota.
	SenderModeMembers = "members"
)

// Sender roles, sent to the webhook as sender_role.
const (
	// RoleOwner is the owner (Policy.Owner): no quota, no notification.
	RoleOwner = "owner"
	// RoleTrusted is a sender in Senders: no quota, but notified under SenderModeMembers.
	RoleTrusted = "trusted"
	// RoleMember is anyone else: monthly quota and notification.
	RoleMember = "member"
)

// QuotaZoneName is the time zone whose calendar month the quota follows.
const QuotaZoneName = "America/Sao_Paulo"

// ntfyTextLimit is how many characters of the call go into a notification.
const ntfyTextLimit = 200

var quotaZone = loadQuotaZone()

func loadQuotaZone() *time.Location {
	loc, err := time.LoadLocation(QuotaZoneName)
	if err != nil {
		// Brazil has had no daylight saving time since 2019.
		return time.FixedZone("-03", -3*60*60)
	}
	return loc
}

// QuotaMonth returns the quota month of t, "YYYY-MM" in America/Sao_Paulo.
func QuotaMonth(t time.Time) string { return t.In(quotaZone).Format("2006-01") }

// caller is who called the bot.
type caller struct {
	role string
	// key identifies the person for the quota: the phone JID when it is known, so
	// the same person never gets a second quota through their LID.
	key  types.JID
	name string
	// used is the quota count after this call (members only).
	used int
}

// identify works out the role and quota key of a message's sender.
func (b *Bridge) identify(ctx context.Context, info types.MessageInfo) caller {
	sender := normalize(info.Sender)
	jids := b.senderJIDs(ctx, info)
	c := caller{role: RoleMember, key: sender, name: strings.TrimSpace(info.PushName)}
	for _, jid := range jids {
		if jid.Server == types.DefaultUserServer {
			c.key = jid
			break
		}
	}
	switch {
	case b.Policy.Owner.Has(jids...):
		c.role = RoleOwner
	case b.Senders.Has(jids...):
		c.role = RoleTrusted
	}
	if c.name == "" {
		c.name = c.key.User
	}
	return c
}

// senderJIDs returns every address known for a message's sender: the sender, the
// alternate address WhatsApp sent with it, and what the LID store records for it.
func (b *Bridge) senderJIDs(ctx context.Context, info types.MessageInfo) []types.JID {
	sender := normalize(info.Sender)
	jids := []types.JID{sender, normalize(info.SenderAlt)}
	if alt := b.WA.AltJID(ctx, sender); !alt.IsEmpty() {
		jids = append(jids, normalize(alt))
	}
	return jids
}

// CanonicalSender returns the quota key of a JID: the phone JID when the LID store
// knows it, otherwise the JID itself without device.
func (b *Bridge) CanonicalSender(ctx context.Context, jid types.JID) types.JID {
	jid = normalize(jid)
	if jid.Server == types.HiddenUserServer {
		if alt := b.WA.AltJID(ctx, jid); alt.Server == types.DefaultUserServer {
			return normalize(alt)
		}
	}
	return jid
}

// admit applies the monthly quota to a call. It reports whether the call goes on to
// the webhook; a member over the quota is answered (once a month) and stopped here.
func (b *Bridge) admit(ctx context.Context, info types.MessageInfo, text string, c *caller) bool {
	if b.SenderPolicy != SenderModeMembers || c.role != RoleMember {
		return true
	}
	month := QuotaMonth(b.Policy.now())
	used, ok, err := b.Store.ConsumeQuota(ctx, c.key.String(), month, c.name, b.MonthlyQuota)
	if err != nil {
		// Fail closed: every call costs a paid run.
		b.Log.Error("quota", "sender", redactJID(c.key), "err", err)
		return false
	}
	if ok {
		c.used = used
		return true
	}
	first, err := b.Store.MarkQuotaWarned(ctx, c.key.String(), month)
	if err != nil {
		b.Log.Error("quota warned", "sender", redactJID(c.key), "err", err)
		return false
	}
	if !first {
		b.Log.Info("quota exhausted, already warned", "chat", redactJID(info.Chat), "id", info.ID,
			"sender", redactJID(c.key), "month", month, "used", used)
		return false
	}
	b.Log.Info("quota exhausted, warning", "chat", redactJID(info.Chat), "id", info.ID,
		"sender", redactJID(c.key), "month", month, "used", used)
	quote := quoteOf(info, text)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		if b.QuotaText != "" {
			if _, err := b.WA.SendText(ctx, info.Chat, b.QuotaText, quote); err != nil {
				b.Log.Warn("send quota reply", "chat", redactJID(info.Chat), "err", err)
			}
		}
		group := b.notifyLabel(ctx, info)
		b.notify(fmt.Sprintf("Zapfast: %s passou do limite", c.name),
			fmt.Sprintf("%s · %d/%d no mês · %s", group, used, b.MonthlyQuota, clip(text, ntfyTextLimit)))
	}()
	return false
}

// notifyCall tells the owner about a call by anyone but the owner. Only under
// SenderModeMembers.
func (b *Bridge) notifyCall(c caller, group, text string) {
	if b.SenderPolicy != SenderModeMembers || c.role == RoleOwner {
		return
	}
	title := fmt.Sprintf("Zapfast: %s de %s", b.Prefix, c.name)
	body := fmt.Sprintf("%s · %s", group, clip(text, ntfyTextLimit))
	if c.role == RoleMember {
		body = fmt.Sprintf("%s · %d/%d no mês · %s", group, c.used, b.MonthlyQuota, clip(text, ntfyTextLimit))
	}
	b.notify(title, body)
}

// notify publishes to ntfy in the background, within NtfyTimeout. A failure is only
// logged: a notification never delays or breaks a call.
func (b *Bridge) notify(title, body string) {
	if b.Ntfy == nil {
		return
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), NtfyTimeout)
		defer cancel()
		if err := b.Ntfy.Publish(ctx, title, body); err != nil {
			b.Log.Warn("ntfy", "err", err)
		}
	}()
}

// clip shortens s to at most n characters, marking the cut with an ellipsis.
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
