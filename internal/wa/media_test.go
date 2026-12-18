package wa

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/bridge"
)

// fakeMedia answers downloads by direct path and records retry receipts.
type fakeMedia struct {
	mu       sync.Mutex
	byPath   map[string]error // direct path -> error (nil = OK)
	receipts []*types.MessageInfo
	onRetry  func(*types.MessageInfo)
}

func (f *fakeMedia) Download(_ context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.byPath[msg.GetDirectPath()]; err != nil {
		return nil, err
	}
	return []byte("data@" + msg.GetDirectPath()), nil
}

func (f *fakeMedia) SendMediaRetryReceipt(_ context.Context, info *types.MessageInfo, _ []byte) error {
	f.mu.Lock()
	f.receipts = append(f.receipts, info)
	cb := f.onRetry
	f.mu.Unlock()
	if cb != nil {
		go cb(info)
	}
	return nil
}

var (
	retryGroup  = types.NewJID("120363000000000001", types.GroupServer)
	retrySender = types.NewJID("5511922222222", types.DefaultUserServer)
	ref         = bridge.MediaRef{Chat: retryGroup, Sender: retrySender, ID: "OLD1"}
)

func image(path string) *waE2E.Message {
	return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String(path), MediaKey: []byte("key")}}
}

func newFetcher(cli *fakeMedia, timeout time.Duration) *mediaFetcher {
	f := newMediaFetcher(cli)
	f.timeout = timeout
	// The fake phone's answer is not encrypted: the IV carries the new path.
	f.decrypt = func(e *events.MediaRetry, _ []byte) (*waMmsRetry.MediaRetryNotification, error) {
		if len(e.IV) == 0 {
			return &waMmsRetry.MediaRetryNotification{Result: waMmsRetry.MediaRetryNotification_NOT_FOUND.Enum()}, nil
		}
		return &waMmsRetry.MediaRetryNotification{
			Result: waMmsRetry.MediaRetryNotification_SUCCESS.Enum(), DirectPath: proto.String(string(e.IV)),
		}, nil
	}
	return f
}

func TestStale403IsRetriedWithNewPath(t *testing.T) {
	for _, status := range []error{whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrMediaDownloadFailedWith404, whatsmeow.ErrMediaDownloadFailedWith410} {
		cli := &fakeMedia{byPath: map[string]error{"/old": status}}
		f := newFetcher(cli, 5*time.Second)
		cli.onRetry = func(info *types.MessageInfo) {
			// Wait until the download is listening, then answer like the phone.
			for {
				f.mu.Lock()
				_, ok := f.waiting[info.ID]
				f.mu.Unlock()
				if ok {
					break
				}
				time.Sleep(time.Millisecond)
			}
			f.onEvent(&events.MediaRetry{MessageID: info.ID, IV: []byte("/new")})
		}
		data, err := f.download(context.Background(), ref, image("/old"))
		if err != nil || string(data) != "data@/new" {
			t.Fatalf("%v: want the download from the new path, got %q, %v", status, data, err)
		}
		if len(cli.receipts) != 1 || cli.receipts[0].ID != "OLD1" || !cli.receipts[0].IsGroup || cli.receipts[0].Sender != retrySender {
			t.Fatalf("%v: unexpected retry receipt %+v", status, cli.receipts)
		}
	}
}

func TestRetryTimeoutIsExpired(t *testing.T) {
	cli := &fakeMedia{byPath: map[string]error{"/old": whatsmeow.ErrMediaDownloadFailedWith403}}
	f := newFetcher(cli, 50*time.Millisecond)
	start := time.Now()
	_, err := f.download(context.Background(), ref, image("/old"))
	if !errors.Is(err, bridge.ErrMediaExpired) {
		t.Fatalf("want ErrMediaExpired after the retry timeout, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("the retry must give up after its timeout")
	}
	if len(f.waiting) != 0 {
		t.Fatal("the waiter must be removed after the timeout")
	}
}

func TestRetryRefusedOrStillStaleIsExpired(t *testing.T) {
	// The phone says the media is gone.
	cli := &fakeMedia{byPath: map[string]error{"/old": whatsmeow.ErrMediaDownloadFailedWith403}}
	f := newFetcher(cli, 5*time.Second)
	cli.onRetry = func(info *types.MessageInfo) {
		time.Sleep(20 * time.Millisecond)
		f.onEvent(&events.MediaRetry{MessageID: info.ID})
	}
	if _, err := f.download(context.Background(), ref, image("/old")); !errors.Is(err, bridge.ErrMediaExpired) {
		t.Fatalf("refused retry: want ErrMediaExpired, got %v", err)
	}
	// The new path is stale too.
	cli2 := &fakeMedia{byPath: map[string]error{"/old": whatsmeow.ErrMediaDownloadFailedWith403, "/new": whatsmeow.ErrMediaDownloadFailedWith410}}
	f2 := newFetcher(cli2, 5*time.Second)
	cli2.onRetry = func(info *types.MessageInfo) {
		time.Sleep(20 * time.Millisecond)
		f2.onEvent(&events.MediaRetry{MessageID: info.ID, IV: []byte("/new")})
	}
	if _, err := f2.download(context.Background(), ref, image("/old")); !errors.Is(err, bridge.ErrMediaExpired) {
		t.Fatalf("stale new path: want ErrMediaExpired, got %v", err)
	}
}

func TestOtherErrorsAreNotRetried(t *testing.T) {
	cli := &fakeMedia{byPath: map[string]error{"/x": errors.New("network down")}}
	f := newFetcher(cli, time.Second)
	if _, err := f.download(context.Background(), ref, image("/x")); err == nil || errors.Is(err, bridge.ErrMediaExpired) {
		t.Fatalf("want a plain failure, got %v", err)
	}
	if len(cli.receipts) != 0 {
		t.Fatal("only 403/404/410 trigger a media retry")
	}
}

func TestDownloadableVideoNote(t *testing.T) {
	ptv := &waE2E.VideoMessage{DirectPath: proto.String("/v/ptv")}
	msg := &waE2E.Message{PtvMessage: ptv}
	if downloadable(msg) != ptv {
		t.Fatal("a video note must be downloadable")
	}
	setDirectPath(msg, "/v/new")
	if ptv.GetDirectPath() != "/v/new" {
		t.Fatalf("direct path = %q", ptv.GetDirectPath())
	}
}

func TestDownloadableUnwrapsWrappers(t *testing.T) {
	sticker := &waE2E.StickerMessage{DirectPath: proto.String("/v/stk")}
	image := &waE2E.ImageMessage{DirectPath: proto.String("/v/img")}
	for name, c := range map[string]struct {
		msg  *waE2E.Message
		want whatsmeow.DownloadableMessage
	}{
		"audio sticker": {&waE2E.Message{AudioStickerMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{StickerMessage: sticker}}}, sticker},
		"ephemeral view-once": {&waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{ImageMessage: image}}}}}, image},
	} {
		if got := downloadable(c.msg); got != c.want {
			t.Errorf("%s: downloadable = %v", name, got)
		}
		setDirectPath(c.msg, "/v/new")
		if c.want.GetDirectPath() != "/v/new" {
			t.Errorf("%s: direct path not set on the inner media", name)
		}
	}
	if downloadable(nil) != nil {
		t.Error("nil message")
	}
}
