// Package bridge holds the zap-bridge logic: which messages to store, when the bot is
// called, and the local HTTP API. It talks to WhatsApp only through the WAClient
// interface, so it can be tested without a live connection.
package bridge

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// PendingReaction is the reaction put on a message while the bot works on it.
const PendingReaction = "⏳"

// RefusalInterval is the minimum time between two refusals in the same group, so
// nobody can use the refusal to make the bot spam a group.
const RefusalInterval = time.Hour

// WAClient is the part of the WhatsApp client the bridge needs.
type WAClient interface {
	GroupSource
	// OwnJIDs returns the bot's own phone JID and LID (either may be empty).
	OwnJIDs() []types.JID
	// IsConnected reports whether the WhatsApp socket is up.
	IsConnected() bool
	// SendText sends text to chat, quoting quote when it is not nil, and returns the new message ID.
	SendText(ctx context.Context, chat types.JID, text string, quote *store.Message) (types.MessageID, error)
	// React sets the bot's reaction on a message; an empty emoji clears it.
	React(ctx context.Context, chat, sender types.JID, id types.MessageID, emoji string) error
	// GroupName returns the group's subject, or "" when it cannot be fetched.
	GroupName(ctx context.Context, chat types.JID) string
}

// Notifier delivers a trigger to the Orca bot.
type Notifier interface {
	Send(ctx context.Context, p TriggerPayload) error
}

// Bridge stores messages from served groups and turns calls to the bot into webhooks.
type Bridge struct {
	WA WAClient
	// Policy decides which groups are active (served).
	Policy  *Policy
	Store   *store.Store
	Senders JIDSet
	// DMTargets lists the private chats (phone JIDs and LIDs) the bridge serves
	// besides active groups: POST /send may write to them, and their messages are
	// stored and may call the bot with the prefix. Every other DM is ignored.
	DMTargets JIDSet
	Prefix    string
	// NoReplyTrigger stops a reply quoting the bot from calling it; only the prefix
	// and a mention of the bot do. The zero value keeps replies as triggers.
	NoReplyTrigger bool
	Notifier       Notifier
	Log            *slog.Logger
	// RefusalText answers a call in a group the policy refuses. Empty disables it.
	RefusalText string
	// OwnerOnlyRefusalText answers a call by anyone but the owner in an owner-member
	// group. Empty falls back to RefusalText.
	OwnerOnlyRefusalText string
	// Media downloads the media of served groups. Nil disables media handling.
	Media *Media
	// Processor transcribes audio and extracts video frames in the background. Optional.
	Processor *Processor

	// SenderPolicy is SenderModeAllowlist (the default: only Senders call the bot) or
	// SenderModeMembers (anyone in an active group, with a quota for members).
	SenderPolicy string
	// MonthlyQuota is how many calls a member may make per month (SenderModeMembers).
	MonthlyQuota int
	// QuotaText answers, once a month, a member over the quota. Empty sends nothing.
	QuotaText string
	// Ntfy notifies the owner of calls by others (SenderModeMembers). Nil disables it.
	Ntfy *Ntfy
	// Watchdog re-sends the webhook, then apologizes, for a call nobody answered.
	// Nil or a zero Timeout disables it. Set it before Start.
	Watchdog *Watchdog

	// ctx bounds the background work started by HandleMessage.
	ctx context.Context
	wg  sync.WaitGroup

	refusalMu sync.Mutex
	refused   map[types.JID]time.Time

	resumeOnce sync.Once

	pendingMu sync.Mutex
	pending   map[string]*pendingCall
}

// Start sets the context for background work and starts the reply watchdog and the
// media processor, if any. Call it before handling events; Wait returns only once ctx
// ends when the watchdog runs.
func (b *Bridge) Start(ctx context.Context) {
	b.ctx = ctx
	if b.Watchdog.enabled() {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.runWatchdog(ctx)
		}()
	}
	if b.Media != nil {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.Media.RepairThumbnails(ctx)
		}()
	}
	if b.Processor != nil {
		b.Processor.Init()
		if b.Media != nil {
			b.Media.OnQueued = b.Processor.Kick
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.Processor.Run(ctx)
		}()
	}
}

// Wait blocks until all in-flight trigger work has finished.
func (b *Bridge) Wait() { b.wg.Wait() }

// HandleEvent is the whatsmeow event handler.
func (b *Bridge) HandleEvent(evt any) {
	switch e := evt.(type) {
	case *events.Message:
		b.HandleMessage(b.ctx, e)
	case *events.GroupInfo:
		// Membership and admin changes (and anything else about the group) can flip
		// its status; look it up again on next use.
		b.Policy.Forget(e.JID)
	case *events.JoinedGroup:
		b.Policy.Forget(e.JID)
	case *events.Connected:
		// Group events sent while the bridge was offline are not replayed.
		b.Policy.ForgetAll()
		if b.Media != nil {
			b.resumeOnce.Do(func() {
				b.wg.Add(1)
				go func() {
					defer b.wg.Done()
					b.Media.ResumePending(b.ctx)
				}()
			})
		}
	}
}

// HandleMessage stores a message from a served group (active or owner-member) or a
// dm_targets chat and, when it calls the bot, reacts ⏳ and notifies the webhook in
// the background. In a group the policy refuses, nothing is stored and a call to the
// bot gets the refusal reply; in an owner-member group, a call by anyone but the
// owner gets it too. Any other direct message is ignored and not stored.
func (b *Bridge) HandleMessage(ctx context.Context, evt *events.Message) {
	info := evt.Info
	if !info.IsGroup {
		b.handleDM(ctx, evt)
		return
	}
	content, ok := extract(evt.Message)
	if !ok {
		return
	}
	status := b.Policy.Status(ctx, info.Chat)
	if !status.Served() {
		if status.Refusable() && b.callsBot(info, content) {
			b.refuse(ctx, info, content, status)
		}
		return
	}
	m := b.save(ctx, normalize(info.Chat), info, content)
	if b.Media != nil && isMediaKind(content.kind) {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.saveMedia(ctx, info, evt.Message)
		}()
	}
	if status.OwnerOnly() {
		if !b.callsBot(info, content) {
			return
		}
		if !b.isOwner(ctx, info) {
			b.refuse(ctx, info, content, status)
			return
		}
	} else if !b.isTrigger(info, content) {
		return
	}
	b.trigger(ctx, info, m, content, status.Access())
}

// isOwner reports whether a message was sent by the owner, matched like sender_role
// owner: by the sender, its alternate address, or what the LID store records for it.
func (b *Bridge) isOwner(ctx context.Context, info types.MessageInfo) bool {
	return b.Policy.Owner.Has(b.senderJIDs(ctx, info)...)
}

// handleDM stores a message of a dm_targets chat, in either direction, under the
// chat's canonical id, and calls the bot only on the prefix: a mention or a reply to
// the bot does not, and the sender check is the same as in groups. Media is not
// downloaded; the row keeps the kind and caption. Logs redact the chat and sender.
func (b *Bridge) handleDM(ctx context.Context, evt *events.Message) {
	info := evt.Info
	chat, ok := b.dmChat(ctx, info.Chat, info.SenderAlt, info.RecipientAlt)
	if !ok {
		return
	}
	content, ok := extract(evt.Message)
	if !ok {
		return
	}
	m := b.save(ctx, chat, info, content)
	if !b.isDMTrigger(ctx, info, content) {
		return
	}
	b.trigger(ctx, info, m, content, "")
}

// isDMTrigger is isTrigger for a direct message: only the prefix calls the bot. The
// sender check also accepts the address the LID store records for the sender.
func (b *Bridge) isDMTrigger(ctx context.Context, info types.MessageInfo, c content) bool {
	if info.IsFromMe || c.text == "" || c.kind == KindReaction || !HasPrefix(c.text, b.Prefix) {
		return false
	}
	if b.SenderPolicy == SenderModeMembers {
		return true
	}
	return b.Senders.Has(info.Sender, info.SenderAlt, b.WA.AltJID(ctx, normalize(info.Sender)))
}

// save stores a message under chat, the id its conversation is kept under.
func (b *Bridge) save(ctx context.Context, chat types.JID, info types.MessageInfo, c content) store.Message {
	m := store.Message{
		Chat:       chat.String(),
		ID:         info.ID,
		Sender:     info.Sender.ToNonAD().String(),
		SenderName: info.PushName,
		Timestamp:  info.Timestamp.UTC(),
		Text:       c.text,
		QuotedID:   c.quotedID,
		Kind:       c.kind,
	}
	if err := b.Store.Save(ctx, m); err != nil {
		b.Log.Error("store message", "chat", redactJID(chat), "id", m.ID, "err", err)
	}
	return m
}

// trigger admits a call to the bot and hands it to the webhook in the background.
// access is the group's tier (GroupStatus.Access), "" for a DM.
func (b *Bridge) trigger(ctx context.Context, info types.MessageInfo, m store.Message, cnt content, access string) {
	c := b.identify(ctx, info)
	if !b.admit(ctx, info, m.Text, &c) {
		return
	}
	sender := m.Sender
	if !info.IsGroup {
		sender = redactJID(info.Sender)
	}
	b.Log.Info("trigger", "chat", redactJID(info.Chat), "kind", chatKind(info), "id", m.ID,
		"sender", sender, "role", c.role, "quota_used", c.used, "access", access)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.handleTrigger(ctx, info, m, cnt, c, access)
	}()
}

// Chat kinds, sent to the webhook as chat_kind.
const (
	ChatKindGroup = "group"
	ChatKindDM    = "dm"
)

func chatKind(info types.MessageInfo) string {
	if info.IsGroup {
		return ChatKindGroup
	}
	return ChatKindDM
}

// notifyLabel names the chat in an ntfy notification: the group's subject, or
// "DM <push name>" for a direct message.
func (b *Bridge) notifyLabel(ctx context.Context, info types.MessageInfo) string {
	if !info.IsGroup {
		return strings.TrimSpace("DM " + info.PushName)
	}
	return b.WA.GroupName(ctx, info.Chat)
}

// chatName is a group's subject, or for a direct message the sender's push name.
func (b *Bridge) chatName(ctx context.Context, info types.MessageInfo) string {
	if !info.IsGroup {
		return info.PushName
	}
	return b.WA.GroupName(ctx, info.Chat)
}

// isTrigger decides whether a stored message calls the bot. The group was already
// checked by HandleMessage; the sender is checked next and only then the trigger, so
// a mention of the bot or a reply to it never authorizes a sender off the allowlist.
// Under SenderModeMembers every member of the group may call; the quota comes later.
func (b *Bridge) isTrigger(info types.MessageInfo, c content) bool {
	if b.SenderPolicy != SenderModeMembers && !b.Senders.Has(info.Sender, info.SenderAlt) {
		return false
	}
	return b.callsBot(info, c)
}

// callsBot reports whether a message is addressed to the bot (prefix, mention or,
// unless NoReplyTrigger is set, a reply to it), whoever sent it.
func (b *Bridge) callsBot(info types.MessageInfo, c content) bool {
	if info.IsFromMe || c.text == "" || c.kind == KindReaction {
		return false
	}
	own := b.WA.OwnJIDs()
	return HasPrefix(c.text, b.Prefix) ||
		Mentions(c.mentioned, own...) ||
		(!b.NoReplyTrigger && c.quotedID != "" && c.quotedSender != "" && Mentions([]string{c.quotedSender}, own...))
}

// refuse replies once with the refusal text, quoting the call, unless the group was
// already refused within RefusalInterval. An owner-member group gets
// OwnerOnlyRefusalText (RefusalText when empty), any other group RefusalText. It never
// reacts and never calls the webhook.
func (b *Bridge) refuse(ctx context.Context, info types.MessageInfo, c content, status GroupStatus) {
	text := b.RefusalText
	if status.OwnerOnly() && b.OwnerOnlyRefusalText != "" {
		text = b.OwnerOnlyRefusalText
	}
	if text == "" {
		return
	}
	chat := normalize(info.Chat)
	now := b.Policy.now()
	b.refusalMu.Lock()
	if last, ok := b.refused[chat]; ok && now.Sub(last) < RefusalInterval {
		b.refusalMu.Unlock()
		b.Log.Info("refusal rate-limited", "chat", chat.String(), "id", info.ID)
		return
	}
	if b.refused == nil {
		b.refused = map[types.JID]time.Time{}
	}
	b.refused[chat] = now
	b.refusalMu.Unlock()

	b.Log.Info("refusing call", "chat", chat.String(), "id", info.ID, "status", status.String())
	quote := quoteOf(info, c.text)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		if _, err := b.WA.SendText(ctx, info.Chat, text, quote); err != nil {
			b.Log.Warn("send refusal", "chat", chat.String(), "err", err)
		}
	}()
}

// quoteOf is the stored form of a message, for SendText to quote it.
func quoteOf(info types.MessageInfo, text string) *store.Message {
	return &store.Message{
		Chat: normalize(info.Chat).String(), ID: info.ID, Sender: info.Sender.ToNonAD().String(), Text: text,
	}
}

// saveMedia records and downloads the media of a new message.
func (b *Bridge) saveMedia(ctx context.Context, info types.MessageInfo, msg *waE2E.Message) {
	ref := MediaRef{Chat: info.Chat, Sender: info.Sender, ID: info.ID, FromMe: info.IsFromMe}
	if _, ok, err := b.Media.Record(ctx, ref, info.Timestamp, msg); err != nil {
		b.Log.Error("record media", "chat", info.Chat.String(), "id", info.ID, "err", err)
		return
	} else if !ok {
		return
	}
	if _, err := b.Media.Download(ctx, ref, msg); err != nil {
		b.Log.Warn("download media", "chat", info.Chat.String(), "id", info.ID, "err", err)
	}
}

func isMediaKind(kind string) bool {
	switch kind {
	case KindImage, KindVideo, KindAudio, KindDocument, KindSticker:
		return true
	}
	return false
}

func (b *Bridge) handleTrigger(ctx context.Context, info types.MessageInfo, m store.Message, cnt content, c caller, access string) {
	if err := b.WA.React(ctx, info.Chat, info.Sender.ToNonAD(), info.ID, PendingReaction); err != nil {
		b.Log.Warn("react pending", "chat", redactJID(info.Chat), "id", m.ID, "err", err)
	}
	p := TriggerPayload{
		Chat:        m.Chat,
		ChatKind:    chatKind(info),
		GroupAccess: access,
		ChatName:    b.chatName(ctx, info),
		ID:          m.ID,
		Sender:      m.Sender,
		SenderName:  m.SenderName,
		SenderRole:  c.role,
		QuotaUsed:   c.used,
		Text:        m.Text,
		Timestamp:   m.Timestamp,
		Quoted:      b.buildQuoted(ctx, m.Chat, cnt),
	}
	b.notifyCall(c, b.notifyLabel(ctx, info), m.Text)
	b.watch(info, p)
	// Webhook.Send logs every failure itself.
	_ = b.Notifier.Send(ctx, p)
}

// buildQuoted assembles the quoted part of a trigger payload, or nil when the trigger
// replied to nothing. The stored copy of the quoted message is preferred; when it is
// not stored (sent before the bot joined the group), the copy WhatsApp embeds in the
// reply fills in text and kind, and the payload still carries id and sender.
func (b *Bridge) buildQuoted(ctx context.Context, chat string, cnt content) *QuotedPayload {
	if cnt.quotedID == "" {
		return nil
	}
	q := &QuotedPayload{ID: cnt.quotedID, Sender: cnt.quotedSender}
	if m, err := b.Store.Get(ctx, chat, cnt.quotedID); err == nil {
		q.Sender, q.SenderName = m.Sender, m.SenderName
		q.Text, q.Kind, q.Timestamp = m.Text, m.Kind, m.Timestamp
	} else if qc, ok := extract(cnt.quoted); ok {
		q.Text, q.Kind = qc.text, qc.kind
	}
	if !isMediaKind(q.Kind) {
		return q
	}
	item, err := b.Store.GetMedia(ctx, chat, cnt.quotedID)
	if err != nil {
		return q
	}
	q.Media = &QuotedMedia{
		Type: item.Kind, Mime: item.Mime, Path: item.Path, Status: item.Status,
		Description: item.Description, Transcript: item.Transcript,
	}
	return q
}

// Message kinds stored in messages.db.
const (
	KindText     = "text"
	KindImage    = "image"
	KindVideo    = "video"
	KindAudio    = "audio"
	KindDocument = "document"
	KindSticker  = "sticker"
	KindReaction = "reaction"
	KindLocation = "location"
	KindContact  = "contact"
	KindPoll     = "poll"
	KindOther    = "other"
)

type content struct {
	kind     string
	text     string
	quotedID string
	// quotedSender is the author of the quoted message, as sent by WhatsApp.
	quotedSender string
	// quoted is the copy of the quoted message WhatsApp embeds in a reply. It fills
	// the trigger payload when the quoted message is not in the store.
	quoted    *waE2E.Message
	mentioned []string
}

// unwrap returns the message inside the wrappers WhatsApp adds around content:
// ephemeral and view-once messages, audio and Lottie stickers (FutureProofMessages
// around a stickerMessage), documents with a caption, edits and the like. Live events
// arrive unwrapped by whatsmeow, but a raw message posted to /media/fetch or stored for
// a later download does not. Unwrapping twice is harmless.
func unwrap(msg *waE2E.Message) *waE2E.Message {
	if msg == nil {
		return nil
	}
	return events.UnwrapMessage(msg)
}

// extract pulls the storable content out of a message. It returns false for
// messages that carry nothing a person wrote (protocol messages, key distribution).
func extract(msg *waE2E.Message) (content, bool) {
	msg = unwrap(msg)
	if msg == nil {
		return content{}, false
	}
	var c content
	var ctxInfo *waE2E.ContextInfo
	switch {
	case msg.Conversation != nil:
		c.kind, c.text = KindText, msg.GetConversation()
	case msg.ExtendedTextMessage != nil:
		m := msg.GetExtendedTextMessage()
		c.kind, c.text, ctxInfo = KindText, m.GetText(), m.GetContextInfo()
	case msg.ImageMessage != nil:
		m := msg.GetImageMessage()
		c.kind, c.text, ctxInfo = KindImage, m.GetCaption(), m.GetContextInfo()
	case msg.VideoMessage != nil, msg.PtvMessage != nil:
		// A video note (PTV, the round video) is a VideoMessage in its own field.
		m := videoOf(msg)
		c.kind, c.text, ctxInfo = KindVideo, m.GetCaption(), m.GetContextInfo()
	case msg.AudioMessage != nil:
		c.kind, ctxInfo = KindAudio, msg.GetAudioMessage().GetContextInfo()
	case msg.DocumentMessage != nil:
		m := msg.GetDocumentMessage()
		c.kind, c.text, ctxInfo = KindDocument, m.GetCaption(), m.GetContextInfo()
		if c.text == "" {
			c.text = m.GetFileName()
		}
	case msg.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage() != nil:
		m := msg.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage()
		c.kind, c.text, ctxInfo = KindDocument, m.GetCaption(), m.GetContextInfo()
		if c.text == "" {
			c.text = m.GetFileName()
		}
	case msg.StickerMessage != nil:
		c.kind, ctxInfo = KindSticker, msg.GetStickerMessage().GetContextInfo()
	case msg.ReactionMessage != nil:
		m := msg.GetReactionMessage()
		c.kind, c.text, c.quotedID = KindReaction, m.GetText(), m.GetKey().GetID()
	case msg.LocationMessage != nil:
		m := msg.GetLocationMessage()
		c.kind, c.text, ctxInfo = KindLocation, m.GetName(), m.GetContextInfo()
	case msg.ContactMessage != nil:
		m := msg.GetContactMessage()
		c.kind, c.text, ctxInfo = KindContact, m.GetDisplayName(), m.GetContextInfo()
	case msg.PollCreationMessage != nil, msg.PollCreationMessageV3 != nil:
		m := msg.GetPollCreationMessage()
		if m == nil {
			m = msg.GetPollCreationMessageV3()
		}
		c.kind, c.text, ctxInfo = KindPoll, m.GetName(), m.GetContextInfo()
	case msg.ProtocolMessage != nil, msg.SenderKeyDistributionMessage != nil:
		return content{}, false
	default:
		c.kind = KindOther
	}
	if ctxInfo != nil {
		c.quotedID = ctxInfo.GetStanzaID()
		c.quotedSender = ctxInfo.GetParticipant()
		c.quoted = ctxInfo.GetQuotedMessage()
		c.mentioned = ctxInfo.GetMentionedJID()
	}
	return c, true
}
