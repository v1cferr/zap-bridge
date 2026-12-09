package wa

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/bridge"
)

// mediaRetryTimeout bounds the wait for the phone's answer to a media retry request.
const mediaRetryTimeout = 30 * time.Second

// DownloadMedia downloads and decrypts the media of msg. When the CDN answers 404 or
// 410 (old media), it asks the phone to upload the file again (a media retry receipt)
// and downloads from the new path. If that fails too, the error wraps
// bridge.ErrMediaExpired.
func (c *Client) DownloadMedia(ctx context.Context, ref bridge.MediaRef, msg *waE2E.Message) ([]byte, error) {
	part := downloadable(msg)
	if part == nil {
		return nil, errors.New("message has no downloadable media")
	}
	data, err := c.Download(ctx, part)
	if !gone(err) {
		return data, err
	}
	path, rerr := c.mediaRetry(ctx, ref, part.GetMediaKey())
	if rerr != nil {
		return nil, fmt.Errorf("%w: %w (media retry: %w)", bridge.ErrMediaExpired, err, rerr)
	}
	retry := proto.Clone(msg).(*waE2E.Message)
	setDirectPath(retry, path)
	data, err = c.Download(ctx, downloadable(retry))
	if gone(err) {
		return nil, fmt.Errorf("%w: %w (after media retry)", bridge.ErrMediaExpired, err)
	}
	return data, err
}

func gone(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// mediaRetry asks the phone to upload the media again and returns the new direct path.
func (c *Client) mediaRetry(ctx context.Context, ref bridge.MediaRef, mediaKey []byte) (string, error) {
	ch := make(chan *events.MediaRetry, 1)
	c.mu.Lock()
	c.retries[ref.ID] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.retries, ref.ID)
		c.mu.Unlock()
	}()

	info := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat: ref.Chat, Sender: ref.Sender, IsFromMe: ref.FromMe,
			IsGroup: ref.Chat.Server == types.GroupServer,
		},
		ID: ref.ID,
	}
	if err := c.SendMediaRetryReceipt(ctx, info, mediaKey); err != nil {
		return "", err
	}
	var evt *events.MediaRetry
	select {
	case evt = <-ch:
	case <-time.After(mediaRetryTimeout):
		return "", errors.New("no answer from the phone")
	case <-ctx.Done():
		return "", ctx.Err()
	}
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if err != nil {
		return "", err
	}
	if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		return "", fmt.Errorf("phone answered %s", notif.GetResult())
	}
	return notif.GetDirectPath(), nil
}

// onEvent hands media retry answers to the download waiting for them.
func (c *Client) onEvent(evt any) {
	e, ok := evt.(*events.MediaRetry)
	if !ok {
		return
	}
	c.mu.Lock()
	ch := c.retries[e.MessageID]
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- e:
		default:
		}
	}
}

// downloadable returns the media part of msg.
func downloadable(msg *waE2E.Message) whatsmeow.DownloadableMessage {
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage()
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage()
	case msg.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage() != nil:
		return msg.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage()
	}
	return nil
}

func setDirectPath(msg *waE2E.Message, path string) {
	switch p := downloadable(msg).(type) {
	case *waE2E.ImageMessage:
		p.DirectPath = proto.String(path)
	case *waE2E.VideoMessage:
		p.DirectPath = proto.String(path)
	case *waE2E.AudioMessage:
		p.DirectPath = proto.String(path)
	case *waE2E.DocumentMessage:
		p.DirectPath = proto.String(path)
	case *waE2E.StickerMessage:
		p.DirectPath = proto.String(path)
	}
}
