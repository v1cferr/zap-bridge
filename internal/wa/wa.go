// Package wa opens the whatsmeow session and adapts *whatsmeow.Client to bridge.WAClient.
package wa

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/bridge"
	"github.com/v1cferr/zap-bridge/internal/store"
)

// SessionDBName is the whatsmeow session database inside the state dir.
const SessionDBName = "session.db"

// Open opens the session database in stateDir and returns a client for its device.
// A fresh database yields a client that is not logged in yet.
func Open(ctx context.Context, stateDir, logLevel string) (*whatsmeow.Client, *sqlstore.Container, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create state dir: %w", err)
	}
	dbLog := waLog.Stdout("db", logLevel, true)
	container, err := sqlstore.New(ctx, "sqlite", store.DSN(filepath.Join(stateDir, SessionDBName)), dbLog)
	if err != nil {
		return nil, nil, fmt.Errorf("open session db: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = container.Close()
		return nil, nil, fmt.Errorf("load device: %w", err)
	}
	cli := whatsmeow.NewClient(device, waLog.Stdout("wa", logLevel, true))
	// One stable connection: whatsmeow reconnects by itself with a growing delay
	// (0s, 2s, 4s, ...), also when the very first connect fails. Nothing in
	// zap-bridge calls Connect again on errors, because rapid connect/disconnect
	// cycles look like abuse to WhatsApp and raise the risk of a ban.
	cli.EnableAutoReconnect = true
	cli.InitialAutoReconnect = true
	return cli, container, nil
}

// Client adapts *whatsmeow.Client to bridge.WAClient.
type Client struct {
	*whatsmeow.Client

	mu    sync.Mutex
	names map[types.JID]string
	// retries holds the downloads waiting for a media retry answer, by message ID.
	retries map[types.MessageID]chan *events.MediaRetry
}

// NewClient wraps cli and registers the handler that routes media retry answers.
func NewClient(cli *whatsmeow.Client) *Client {
	c := &Client{Client: cli, names: map[types.JID]string{}, retries: map[types.MessageID]chan *events.MediaRetry{}}
	cli.AddEventHandler(c.onEvent)
	return c
}

// OwnJIDs returns the bot's phone JID and LID.
func (c *Client) OwnJIDs() []types.JID {
	var out []types.JID
	if id := c.Store.ID; id != nil {
		out = append(out, id.ToNonAD())
	}
	if !c.Store.LID.IsEmpty() {
		out = append(out, c.Store.LID.ToNonAD())
	}
	return out
}

// SendText sends a text message, as a reply to quote when it is set.
func (c *Client) SendText(ctx context.Context, chat types.JID, text string, quote *store.Message) (types.MessageID, error) {
	msg := &waE2E.Message{Conversation: proto.String(text)}
	if quote != nil {
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String(text),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String(quote.ID),
				Participant:   proto.String(quote.Sender),
				QuotedMessage: &waE2E.Message{Conversation: proto.String(quote.Text)},
			},
		}}
	}
	resp, err := c.SendMessage(ctx, chat, msg)
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

// React sets (or with an empty emoji, clears) the bot's reaction on a message.
func (c *Client) React(ctx context.Context, chat, sender types.JID, id types.MessageID, emoji string) error {
	_, err := c.SendMessage(ctx, chat, c.BuildReaction(chat, sender, id, emoji))
	return err
}

// GroupName returns the cached group subject, fetching it on first use.
func (c *Client) GroupName(ctx context.Context, chat types.JID) string {
	c.mu.Lock()
	name, ok := c.names[chat]
	c.mu.Unlock()
	if ok {
		return name
	}
	info, err := c.GetGroupInfo(ctx, chat)
	if err != nil {
		return ""
	}
	c.mu.Lock()
	c.names[chat] = info.Name
	c.mu.Unlock()
	return info.Name
}

// ForgetGroupName drops a cached subject, for when the group is renamed.
func (c *Client) ForgetGroupName(chat types.JID) {
	c.mu.Lock()
	delete(c.names, chat)
	c.mu.Unlock()
}

// GroupParticipants fetches the group's member list, mapping "not a member" and "no
// such group" to bridge.ErrNotInGroup. It refreshes the cached subject on the way.
func (c *Client) GroupParticipants(ctx context.Context, chat types.JID) ([]types.GroupParticipant, error) {
	info, err := c.GetGroupInfo(ctx, chat)
	if errors.Is(err, whatsmeow.ErrNotInGroup) || errors.Is(err, whatsmeow.ErrGroupNotFound) {
		return nil, fmt.Errorf("%w: %w", bridge.ErrNotInGroup, err)
	}
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.names[chat] = info.Name
	c.mu.Unlock()
	return info.Participants, nil
}

// AltJID returns the LID of a phone JID or the phone JID of a LID, as recorded in the
// local LID store, or an empty JID when it is unknown.
func (c *Client) AltJID(ctx context.Context, jid types.JID) types.JID {
	return AltJID(ctx, c.Client, jid)
}

// AltJID is Client.AltJID for a bare *whatsmeow.Client.
func AltJID(ctx context.Context, cli *whatsmeow.Client, jid types.JID) types.JID {
	var alt types.JID
	var err error
	switch jid.Server {
	case types.DefaultUserServer:
		alt, err = cli.Store.LIDs.GetLIDForPN(ctx, jid)
	case types.HiddenUserServer:
		alt, err = cli.Store.LIDs.GetPNForLID(ctx, jid)
	}
	if err != nil {
		return types.JID{}
	}
	return alt
}
