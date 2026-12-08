// Package bridge holds the zap-bridge logic: which messages to store, when the bot is
// called, and the local HTTP API. It talks to WhatsApp only through the WAClient
// interface, so it can be tested without a live connection.
package bridge

import (
	"context"
	"log/slog"
	"sync"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// PendingReaction is the reaction put on a message while the bot works on it.
const PendingReaction = "⏳"

// WAClient is the part of the WhatsApp client the bridge needs.
type WAClient interface {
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

// Bridge stores messages from allowed groups and turns calls to the bot into webhooks.
type Bridge struct {
	WA       WAClient
	Store    *store.Store
	Groups   JIDSet
	Senders  JIDSet
	Prefix   string
	Notifier Notifier
	Log      *slog.Logger

	// ctx bounds the background work started by HandleMessage.
	ctx context.Context
	wg  sync.WaitGroup
}

// Start sets the context for background trigger work. Call it before handling events.
func (b *Bridge) Start(ctx context.Context) { b.ctx = ctx }

// Wait blocks until all in-flight trigger work has finished.
func (b *Bridge) Wait() { b.wg.Wait() }

// HandleEvent is the whatsmeow event handler.
func (b *Bridge) HandleEvent(evt any) {
	if msg, ok := evt.(*events.Message); ok {
		b.HandleMessage(b.ctx, msg)
	}
}

// HandleMessage stores a message from an allowed group and, when it calls the bot,
// reacts ⏳ and notifies the webhook in the background.
func (b *Bridge) HandleMessage(ctx context.Context, evt *events.Message) {
	info := evt.Info
	if !info.IsGroup || !b.Groups.Has(info.Chat) {
		return
	}
	content, ok := extract(evt.Message)
	if !ok {
		return
	}
	m := store.Message{
		Chat:       info.Chat.String(),
		ID:         info.ID,
		Sender:     info.Sender.ToNonAD().String(),
		SenderName: info.PushName,
		Timestamp:  info.Timestamp.UTC(),
		Text:       content.text,
		QuotedID:   content.quotedID,
		Kind:       content.kind,
	}
	if err := b.Store.Save(ctx, m); err != nil {
		b.Log.Error("store message", "chat", m.Chat, "id", m.ID, "err", err)
	}
	if !b.isTrigger(info, content) {
		return
	}
	b.Log.Info("trigger", "chat", m.Chat, "id", m.ID, "sender", m.Sender)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.handleTrigger(ctx, info, m)
	}()
}

// isTrigger decides whether a stored message calls the bot. The group was already
// checked by HandleMessage; the sender is checked next and only then the trigger, so
// a mention of the bot or a reply to it never authorizes a sender off the allowlist.
func (b *Bridge) isTrigger(info types.MessageInfo, c content) bool {
	if info.IsFromMe || c.text == "" || c.kind == KindReaction {
		return false
	}
	if !b.Senders.Has(info.Sender, info.SenderAlt) {
		return false
	}
	own := b.WA.OwnJIDs()
	return HasPrefix(c.text, b.Prefix) ||
		Mentions(c.mentioned, own...) ||
		(c.quotedID != "" && c.quotedSender != "" && Mentions([]string{c.quotedSender}, own...))
}

func (b *Bridge) handleTrigger(ctx context.Context, info types.MessageInfo, m store.Message) {
	if err := b.WA.React(ctx, info.Chat, info.Sender.ToNonAD(), info.ID, PendingReaction); err != nil {
		b.Log.Warn("react pending", "chat", m.Chat, "id", m.ID, "err", err)
	}
	p := TriggerPayload{
		Chat:       m.Chat,
		ChatName:   b.WA.GroupName(ctx, info.Chat),
		ID:         m.ID,
		Sender:     m.Sender,
		SenderName: m.SenderName,
		Text:       m.Text,
		Timestamp:  m.Timestamp,
	}
	// Webhook.Send logs every failure itself.
	_ = b.Notifier.Send(ctx, p)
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
	mentioned    []string
}

// extract pulls the storable content out of a message. It returns false for
// messages that carry nothing a person wrote (protocol messages, key distribution).
func extract(msg *waE2E.Message) (content, bool) {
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
	case msg.VideoMessage != nil:
		m := msg.GetVideoMessage()
		c.kind, c.text, ctxInfo = KindVideo, m.GetCaption(), m.GetContextInfo()
	case msg.AudioMessage != nil:
		c.kind, ctxInfo = KindAudio, msg.GetAudioMessage().GetContextInfo()
	case msg.DocumentMessage != nil:
		m := msg.GetDocumentMessage()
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
		c.mentioned = ctxInfo.GetMentionedJID()
	}
	return c, true
}
