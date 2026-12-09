package bridge

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

func fetchBody(t *testing.T, chat, id string, msg *waE2E.Message) string {
	t.Helper()
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"chat":%q,"id":%q,"sender":%q,"timestamp":1700000000,"message_b64":%q}`,
		chat, id, bobPhone.String(), base64.StdEncoding.EncodeToString(raw))
}

func TestFetchIsIdempotent(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	body := fetchBody(t, allowedGroup.String(), "OLD1", imageMessage("old photo", 8))

	rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch", body)
	if rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded || out["caption"] != "old photo" {
		t.Fatalf("first fetch: %d %v", rec.Code, out)
	}
	if _, ok := out["raw"]; ok {
		t.Fatal("the stored message (media key) must never be served")
	}
	rec, out = doJSON(t, b.Handler(), "POST", "/media/fetch", body)
	if rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded {
		t.Fatalf("second fetch: %d %v", rec.Code, out)
	}
	if dl.calls != 1 {
		t.Fatalf("re-posting a downloaded item must not download again, got %d downloads", dl.calls)
	}
	// Historical items do not appear in the messages table.
	if stored(t, b, allowedGroup) != 0 {
		t.Fatal("a fetched item must not be stored as a message")
	}
}

func TestFetchExpiredSavesThumbnail(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	dl.err = fmt.Errorf("%w: 410", ErrMediaExpired)

	rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLD2", imageMessage("", 8)))
	if rec.Code != http.StatusOK || out["status"] != store.MediaExpired {
		t.Fatalf("want expired, got %d %v", rec.Code, out)
	}
	path, _ := out["path"].(string)
	if filepath.Base(path) != "OLD2.thumb.jpg" {
		t.Fatalf("want the thumbnail as fallback, got path %q", path)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "THUMB" {
		t.Fatalf("thumbnail file: %q, %v", data, err)
	}
	checkMode(t, path, 0o600)

	// An expired item is final: re-posting does not try again.
	doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLD2", imageMessage("", 8)))
	if dl.calls != 1 {
		t.Fatalf("expired items are not downloaded again, got %d downloads", dl.calls)
	}

	// Without a thumbnail, the item is expired with no file.
	audio := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String("audio/ogg"), DirectPath: proto.String("/v/a")}}
	_, out = doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLD3", audio))
	if out["status"] != store.MediaExpired || out["path"] != nil {
		t.Fatalf("expired audio: %v", out)
	}
}

func TestFetchRetriesFailures(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	dl.err = errors.New("network down")
	body := fetchBody(t, allowedGroup.String(), "OLD4", imageMessage("", 8))
	if _, out := doJSON(t, b.Handler(), "POST", "/media/fetch", body); out["status"] != store.MediaFailed || out["error"] != "network down" {
		t.Fatalf("want failed, got %v", out)
	}
	dl.err = nil
	if _, out := doJSON(t, b.Handler(), "POST", "/media/fetch", body); out["status"] != store.MediaDownloaded {
		t.Fatalf("a failed item is retried on re-post, got %v", out)
	}
}

func TestFetchRefusesInactiveGroups(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	for _, chat := range []string{otherGroup.String(), alicePhone.String()} {
		rec, _ := doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, chat, "X", imageMessage("", 8)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: want 403, got %d", chat, rec.Code)
		}
	}
	if dl.calls != 0 {
		t.Fatal("nothing may be downloaded for an inactive group")
	}
	if list, _ := b.Store.ListMedia(t.Context(), store.MediaQuery{Limit: 10}); len(list) != 0 {
		t.Fatal("nothing may be recorded for an inactive group")
	}
}

func TestFetchBadRequests(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	g := allowedGroup.String()
	text, _ := proto.Marshal(&waE2E.Message{Conversation: proto.String("hi")})
	for _, body := range []string{
		`not json`,
		`{"chat":"` + g + `","id":"X","sender":"` + bobPhone.String() + `","timestamp":1,"message_b64":"%%%"}`,
		`{"chat":"` + g + `","id":"X","sender":"` + bobPhone.String() + `","timestamp":1,"message_b64":"` + base64.StdEncoding.EncodeToString(text) + `"}`,
		`{"chat":"` + g + `","id":"","sender":"` + bobPhone.String() + `","timestamp":1,"message_b64":"AA=="}`,
		`{"chat":"` + g + `","id":"X","sender":"` + bobPhone.String() + `","timestamp":"yesterday","message_b64":"AA=="}`,
	} {
		if rec, _ := doJSON(t, b.Handler(), "POST", "/media/fetch", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d", body, rec.Code)
		}
	}
	// An RFC 3339 timestamp works too.
	raw, _ := proto.Marshal(imageMessage("", 8))
	body := `{"chat":"` + g + `","id":"TS","sender":"` + bobPhone.String() + `","timestamp":"2024-01-02T03:04:05Z","message_b64":"` +
		base64.StdEncoding.EncodeToString(raw) + `"}`
	if rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch", body); rec.Code != http.StatusOK || out["timestamp"] != "2024-01-02T03:04:05Z" {
		t.Fatalf("RFC 3339 timestamp: %d %v", rec.Code, out)
	}
}
