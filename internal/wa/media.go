package wa

import (
	"context"
	"errors"
	"fmt"
	"sync"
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

// mediaClient is the part of *whatsmeow.Client that media downloads use.
type mediaClient interface {
	Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
	SendMediaRetryReceipt(ctx context.Context, message *types.MessageInfo, mediaKey []byte) error
}

// mediaFetcher downloads media and runs media retries: when the CDN refuses a stale
// path, it asks the phone to upload the file again and waits for the new path.
type mediaFetcher struct {
	cli     mediaClient
	timeout time.Duration
	decrypt func(*events.MediaRetry, []byte) (*waMmsRetry.MediaRetryNotification, error)

	mu      sync.Mutex
	waiting map[types.MessageID]chan *events.MediaRetry
}

func newMediaFetcher(cli mediaClient) *mediaFetcher {
	return &mediaFetcher{
		cli: cli, timeout: mediaRetryTimeout, decrypt: whatsmeow.DecryptMediaRetryNotification,
		waiting: map[types.MessageID]chan *events.MediaRetry{},
	}
}

// DownloadMedia downloads and decrypts the media of msg. When the CDN answers 403, 404
// or 410 (old media: the path went stale or the file was removed), it asks the phone
// to upload the file again (a media retry receipt) and downloads from the new path.
// If that fails too, the error wraps bridge.ErrMediaExpired.
func (c *Client) DownloadMedia(ctx context.Context, ref bridge.MediaRef, msg *waE2E.Message) ([]byte, error) {
	return c.media.download(ctx, ref, msg)
}

func (f *mediaFetcher) download(ctx context.Context, ref bridge.MediaRef, msg *waE2E.Message) ([]byte, error) {
	part := downloadable(msg)
	if part == nil {
		return nil, errors.New("message has no downloadable media")
	}
	data, err := f.cli.Download(ctx, part)
	if !stale(err) {
		return data, err
	}
	path, rerr := f.retry(ctx, ref, part.GetMediaKey())
	if rerr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w (media retry: %w)", bridge.ErrMediaExpired, err, rerr)
	}
	retry := proto.Clone(msg).(*waE2E.Message)
	setDirectPath(retry, path)
	data, err = f.cli.Download(ctx, downloadable(retry))
	if stale(err) {
		return nil, fmt.Errorf("%w: %w (after media retry)", bridge.ErrMediaExpired, err)
	}
	return data, err
}

// stale reports a CDN refusal that a media retry may fix.
func stale(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// retry asks the phone to upload the media again and returns the new direct path.
func (f *mediaFetcher) retry(ctx context.Context, ref bridge.MediaRef, mediaKey []byte) (string, error) {
	if len(mediaKey) == 0 {
		return "", errors.New("message has no media key")
	}
	ch := make(chan *events.MediaRetry, 1)
	f.mu.Lock()
	f.waiting[ref.ID] = ch
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.waiting, ref.ID)
		f.mu.Unlock()
	}()

	info := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat: ref.Chat, Sender: ref.Sender, IsFromMe: ref.FromMe,
			IsGroup: ref.Chat.Server == types.GroupServer,
		},
		ID: ref.ID,
	}
	if err := f.cli.SendMediaRetryReceipt(ctx, info, mediaKey); err != nil {
		return "", err
	}
	var evt *events.MediaRetry
	select {
	case evt = <-ch:
	case <-time.After(f.timeout):
		return "", fmt.Errorf("no answer from the phone within %s", f.timeout)
	case <-ctx.Done():
		return "", ctx.Err()
	}
	notif, err := f.decrypt(evt, mediaKey)
	if err != nil {
		return "", err
	}
	if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		return "", fmt.Errorf("phone answered %s", notif.GetResult())
	}
	return notif.GetDirectPath(), nil
}

// onEvent hands media retry answers to the download waiting for them.
func (f *mediaFetcher) onEvent(evt any) {
	e, ok := evt.(*events.MediaRetry)
	if !ok {
		return
	}
	f.mu.Lock()
	ch := f.waiting[e.MessageID]
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- e:
		default:
		}
	}
}

// downloadable returns the media part of msg.
func downloadable(msg *waE2E.Message) whatsmeow.DownloadableMessage {
	if msg == nil {
		return nil
	}
	// Raw messages (POST /media/fetch, or the stored copy) may still be wrapped.
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage()
	case msg.GetPtvMessage() != nil:
		return msg.GetPtvMessage()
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
