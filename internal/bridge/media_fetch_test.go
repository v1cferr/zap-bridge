package bridge

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

	// Re-posting an expired item tries again; a still-expired item stays expired.
	doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLD2", imageMessage("", 8)))
	if dl.calls != 2 {
		t.Fatalf("re-posting an expired item must try again, got %d downloads", dl.calls)
	}
	dl.err = nil
	if _, out := doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLD2", imageMessage("", 8))); out["status"] != store.MediaDownloaded {
		t.Fatalf("an expired item that comes back is downloaded, got %v", out)
	}
	dl.err = fmt.Errorf("%w: 410", ErrMediaExpired)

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

func TestMediaRetryEndpoint(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	g := allowedGroup.String()
	h := b.Handler()

	// A stale path (403 at the CDN, media retry failed) expires the item with its thumbnail.
	dl.err = fmt.Errorf("%w: download failed with status code 403", ErrMediaExpired)
	if _, out := doJSON(t, h, "POST", "/media/fetch", fetchBody(t, g, "OLD1", imageMessage("", 8))); out["status"] != store.MediaExpired ||
		filepath.Base(out["path"].(string)) != "OLD1.thumb.jpg" {
		t.Fatalf("403: want expired with thumbnail, got %v", out)
	}
	// A plain failure keeps its message too.
	dl.err = errors.New("network down")
	doJSON(t, h, "POST", "/media/fetch", fetchBody(t, g, "OLD2", imageMessage("", 8)))

	dl.err = nil
	for _, id := range []string{"OLD1", "OLD2"} {
		rec, out := doJSON(t, h, "POST", "/media/retry", `{"chat":"`+g+`","id":"`+id+`"}`)
		if rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded || filepath.Base(out["path"].(string)) != id+".jpg" {
			t.Fatalf("retry %s: %d %v", id, rec.Code, out)
		}
	}
	calls := dl.calls
	if rec, out := doJSON(t, h, "POST", "/media/retry", `{"chat":"`+g+`","id":"OLD1"}`); rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded || dl.calls != calls {
		t.Fatalf("retrying a downloaded item is a no-op: %d %v, %d downloads", rec.Code, out, dl.calls-calls)
	}

	// An item recorded without its message cannot be retried.
	if _, err := b.Store.AddMedia(t.Context(), store.Media{Chat: g, ID: "NORAW", Kind: KindImage, Status: store.MediaFailed}); err != nil {
		t.Fatal(err)
	}
	for body, code := range map[string]int{
		`{"chat":"` + g + `","id":"NORAW"}`:                  http.StatusConflict,
		`{"chat":"` + g + `","id":"NOPE"}`:                   http.StatusNotFound,
		`{"chat":"` + otherGroup.String() + `","id":"OLD1"}`: http.StatusForbidden,
		`{"chat":"` + g + `"}`:                               http.StatusNotFound,
		`nope`:                                               http.StatusBadRequest,
	} {
		if rec, _ := doJSON(t, h, "POST", "/media/retry", body); rec.Code != code {
			t.Errorf("%s: want %d, got %d", body, code, rec.Code)
		}
	}
}

func TestExpiredThumbnailForEveryKind(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	dl.err = fmt.Errorf("%w: download failed with status code 403", ErrMediaExpired)
	g := allowedGroup.String()
	h := b.Handler()
	msgs := map[string]*waE2E.Message{
		"IMG": imageMessage("", 8),
		"VID": {VideoMessage: &waE2E.VideoMessage{Mimetype: proto.String("video/mp4"), DirectPath: proto.String("/v"), JPEGThumbnail: []byte("VTHUMB")}},
		"DOC": {DocumentMessage: &waE2E.DocumentMessage{Mimetype: proto.String("application/pdf"), FileName: proto.String("a.pdf"),
			DirectPath: proto.String("/d"), JPEGThumbnail: []byte("DTHUMB")}},
	}
	for id, msg := range msgs {
		rec, out := doJSON(t, h, "POST", "/media/fetch", fetchBody(t, g, id, msg))
		if rec.Code != http.StatusOK || out["status"] != store.MediaExpired || out["thumbnail_only"] != true ||
			filepath.Base(fmt.Sprint(out["path"])) != id+".thumb.jpg" {
			t.Fatalf("%s: %d %v", id, rec.Code, out)
		}
		if rec := getRaw(t, h, "/media/file?chat="+g+"&id="+id); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
			t.Fatalf("%s: thumbnail not served: %d", id, rec.Code)
		}
	}
	_, out := doJSON(t, h, "GET", "/media?status=expired", "")
	for _, raw := range out["media"].([]any) {
		if it := raw.(map[string]any); it["thumbnail_only"] != true || it["path"] == nil {
			t.Fatalf("listing lacks the thumbnail: %v", it)
		}
	}

	// A later expiry from a message without a thumbnail keeps the stored one's.
	bare := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), DirectPath: proto.String("/x"), MediaKey: []byte("k")}}
	if _, out := doJSON(t, h, "POST", "/media/fetch", fetchBody(t, g, "IMG", bare)); out["thumbnail_only"] != true {
		t.Fatalf("thumbnail lost on re-expiry: %v", out)
	}
}

func TestThumbnailRepairAndSkipDownload(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	ctx := t.Context()
	g := allowedGroup.String()
	h := b.Handler()

	// Items expired by an older version: one whose stored message has a thumbnail,
	// one without.
	withThumb, _ := proto.Marshal(imageMessage("", 8))
	bare, _ := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/x")}})
	for id, raw := range map[string][]byte{"T1": withThumb, "T2": bare} {
		if _, err := b.Store.AddMedia(ctx, store.Media{Chat: g, ID: id, Kind: KindImage, Status: store.MediaExpired, Raw: raw}); err != nil {
			t.Fatal(err)
		}
	}
	b.Media.RepairThumbnails(ctx)
	if it, _ := b.Store.GetMedia(ctx, g, "T1"); !it.ThumbnailOnly || filepath.Base(it.Path) != "T1.thumb.jpg" {
		t.Fatalf("repair: %+v", it)
	}
	if it, _ := b.Store.GetMedia(ctx, g, "T2"); it.Path != "" {
		t.Fatalf("nothing to repair without a thumbnail: %+v", it)
	}

	// Re-posting T2 with a thumbnail and skip_download fills it in without a download.
	body := strings.Replace(fetchBody(t, g, "T2", imageMessage("", 8)), `}`, `,"skip_download":true}`, 1)
	rec, out := doJSON(t, h, "POST", "/media/fetch", body)
	if rec.Code != http.StatusOK || out["thumbnail_only"] != true || out["status"] != store.MediaExpired {
		t.Fatalf("skip_download: %d %v", rec.Code, out)
	}
	// skip_download on a new item only records it.
	body = strings.Replace(fetchBody(t, g, "NEW", imageMessage("", 8)), `}`, `,"skip_download":true}`, 1)
	if _, out := doJSON(t, h, "POST", "/media/fetch", body); out["status"] != store.MediaPending {
		t.Fatalf("skip_download on a new item: %v", out)
	}
	if dl.calls != 0 {
		t.Fatalf("skip_download must not download, got %d", dl.calls)
	}
}

func TestTooLargeKeepsMessageForRetry(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	g := allowedGroup.String()
	doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, g, "BIG", imageMessage("", 2<<20)))
	b.Media.MaxBytes = 4 << 20
	if rec, out := doJSON(t, b.Handler(), "POST", "/media/retry", `{"chat":"`+g+`","id":"BIG"}`); rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded {
		t.Fatalf("a too-large item can be retried after raising media_max_mb: %d %v", rec.Code, out)
	}
}
