package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

type fakeDL struct {
	mu    sync.Mutex
	calls int
	data  []byte
	err   error
	// audio and audioErr answer downloads of a bare AudioMessage (the sound of an audio
	// sticker) when either is set.
	audio    []byte
	audioErr error
}

func (f *fakeDL) DownloadMedia(_ context.Context, _ MediaRef, msg *waE2E.Message) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if msg.GetAudioMessage() != nil && (f.audio != nil || f.audioErr != nil) {
		return f.audio, f.audioErr
	}
	return f.data, f.err
}

func withMedia(t *testing.T, b *Bridge) *fakeDL {
	t.Helper()
	dl := &fakeDL{data: []byte("JPEGDATA")}
	b.Media = &Media{Store: b.Store, DL: dl, Dir: filepath.Join(t.TempDir(), "media"), MaxBytes: 1 << 20, Log: b.Log}
	return dl
}

func imageMessage(caption string, size uint64) *waE2E.Message {
	return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype: proto.String("image/jpeg"), Caption: proto.String(caption), FileLength: proto.Uint64(size),
		JPEGThumbnail: []byte("THUMB"), DirectPath: proto.String("/v/t62/x"), MediaKey: []byte("k"),
	}}
}

func mediaEvt(chat, sender types.JID, id string, msg *waE2E.Message) *events.Message {
	evt := textMsg(chat, sender, id, "")
	evt.Message = msg
	return evt
}

func TestNewMessageMediaIsDownloaded(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	ctx := context.Background()
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "IMG1", imageMessage("the menu", 8)))
	b.HandleMessage(ctx, mediaEvt(otherGroup, bobPhone, "IMG2", imageMessage("not served", 8)))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "STK1", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{Mimetype: proto.String("image/webp")}}))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "BIG1", imageMessage("", 2<<20)))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "AUD1", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		Mimetype: proto.String("audio/ogg; codecs=opus"), PTT: proto.Bool(true), DirectPath: proto.String("/v/a"),
	}}))
	b.Wait()

	item, err := b.Store.GetMedia(ctx, allowedGroup.String(), "IMG1")
	if err != nil || item.Status != store.MediaDownloaded || item.Caption != "the menu" || item.Processing != store.ProcNone || item.Raw != nil {
		t.Fatalf("IMG1 = %+v, %v", item, err)
	}
	want := filepath.Join(b.Media.Dir, allowedGroup.String(), "IMG1.jpg")
	if item.Path != want {
		t.Fatalf("path = %q, want %q", item.Path, want)
	}
	checkMode(t, item.Path, 0o600)
	checkMode(t, filepath.Dir(item.Path), 0o700)
	checkMode(t, b.Media.Dir, 0o700)
	if data, _ := os.ReadFile(item.Path); string(data) != "JPEGDATA" {
		t.Fatalf("file content %q", data)
	}

	if _, err := b.Store.GetMedia(ctx, otherGroup.String(), "IMG2"); err == nil {
		t.Fatal("media of an inactive group must not be recorded")
	}
	if _, err := b.Store.GetMedia(ctx, allowedGroup.String(), "STK1"); err == nil {
		t.Fatal("stickers are skipped by default")
	}
	if big, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "BIG1"); big.Status != store.MediaFailed || big.Path != "" {
		t.Fatalf("too large: %+v", big)
	}
	if aud, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "AUD1"); aud.Status != store.MediaDownloaded ||
		aud.Processing != store.ProcQueued || filepath.Ext(aud.Path) != ".ogg" {
		t.Fatalf("audio: %+v", aud)
	}
	if dl.calls != 2 {
		t.Fatalf("want 2 downloads (image, audio), got %d", dl.calls)
	}

	// GET /messages carries the media summary.
	_, out := doJSON(t, b.Handler(), "GET", "/messages?chat="+allowedGroup.String(), "")
	found := false
	for _, raw := range out["messages"].([]any) {
		m := raw.(map[string]any)
		if m["id"] != "IMG1" {
			continue
		}
		media, _ := m["media"].(map[string]any)
		found = media["kind"] == "image" && media["path"] == want && media["mime"] == "image/jpeg"
	}
	if !found {
		t.Fatalf("IMG1 summary missing from GET /messages: %v", out)
	}
}

func TestStickersWhenEnabled(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	b.Media.Stickers = true
	b.HandleMessage(context.Background(), mediaEvt(allowedGroup, bobPhone, "STK1",
		&waE2E.Message{StickerMessage: &waE2E.StickerMessage{Mimetype: proto.String("image/webp")}}))
	b.Wait()
	if item, err := b.Store.GetMedia(context.Background(), allowedGroup.String(), "STK1"); err != nil || filepath.Ext(item.Path) != ".webp" {
		t.Fatalf("sticker = %+v, %v", item, err)
	}
}

func TestExtension(t *testing.T) {
	for _, c := range []struct{ mime, name, want string }{
		{"image/jpeg", "", "jpg"},
		{"audio/ogg; codecs=opus", "", "ogg"},
		{"application/pdf", "Ata da reunião.PDF", "pdf"},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "notes.docx", "docx"},
		{"application/x-unknown", "weird.name with spaces!", "bin"},
		{"", "", "bin"},
	} {
		if got := extension(c.mime, c.name); got != c.want {
			t.Errorf("extension(%q, %q) = %q, want %q", c.mime, c.name, got, c.want)
		}
	}
	for in, want := range map[string]string{"../../etc": "_.._etc", "..": "_", "a/b": "a_b", "3EB0.ABC": "3EB0.ABC"} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func checkMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s: mode %s, want %s", path, got, fmt.Sprint(want))
	}
}

func videoMessage() *waE2E.Message {
	return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
		Mimetype: proto.String("video/mp4"), FileLength: proto.Uint64(8), DirectPath: proto.String("/v/v"),
	}}
}

// GIFs are VideoMessages with GifPlayback; video notes (PTV, round videos) are
// VideoMessages in Message.PtvMessage. Both are indexed and processed as video.
func TestGifAndVideoNoteAreVideo(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	ctx := context.Background()
	video := func() *waE2E.VideoMessage {
		return &waE2E.VideoMessage{Mimetype: proto.String("video/mp4"), DirectPath: proto.String("/v/v"), FileLength: proto.Uint64(8)}
	}
	gif := video()
	gif.GifPlayback = proto.Bool(true)
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "GIF1", &waE2E.Message{VideoMessage: gif}))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "PTV1", &waE2E.Message{PtvMessage: video()}))
	b.Wait()

	for _, id := range []string{"GIF1", "PTV1"} {
		item, err := b.Store.GetMedia(ctx, allowedGroup.String(), id)
		if err != nil || item.Kind != KindVideo || item.Status != store.MediaDownloaded ||
			item.Processing != store.ProcQueued || filepath.Ext(item.Path) != ".mp4" {
			t.Fatalf("%s = %+v, %v", id, item, err)
		}
		msg, err := b.Store.Get(ctx, allowedGroup.String(), id)
		if err != nil || msg.Kind != KindVideo {
			t.Fatalf("%s message = %+v, %v", id, msg, err)
		}
	}
	if dl.calls != 2 {
		t.Fatalf("want 2 downloads, got %d", dl.calls)
	}
}
