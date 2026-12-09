package bridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/v1cferr/zap-bridge/internal/store"
)

func getRaw(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	return rec
}

func TestMediaAPI(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	ctx := context.Background()
	g := allowedGroup.String()
	h := b.Handler()

	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "IMG1", imageMessage("one", 8)))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "VID1", videoMessage()))
	b.Wait()
	// A video with frames, as the processor leaves it.
	frame := filepath.Join(b.Media.Dir, g, "VID1.frames", "0.jpg")
	if err := os.MkdirAll(filepath.Dir(frame), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frame, []byte("FRAME0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.FinishProcessing(ctx, g, "VID1", store.ProcDone, "", "oi", []string{frame}); err != nil {
		t.Fatal(err)
	}
	// An item of a group that is no longer active.
	if _, err := b.Store.AddMedia(ctx, store.Media{Chat: otherGroup.String(), ID: "OLD", Timestamp: time.Now(), Kind: KindImage}); err != nil {
		t.Fatal(err)
	}

	// List.
	rec, out := doJSON(t, h, "GET", "/media", "")
	items, _ := out["media"].([]any)
	if rec.Code != http.StatusOK || len(items) != 2 {
		t.Fatalf("list: %d %v", rec.Code, out)
	}
	_, out = doJSON(t, h, "GET", "/media?chat="+g+"&status=downloaded&limit=1", "")
	items, _ = out["media"].([]any)
	if len(items) != 1 {
		t.Fatalf("limit=1: %v", out)
	}
	for target, code := range map[string]int{
		"/media?chat=" + otherGroup.String(): http.StatusForbidden,
		"/media?status=weird":                http.StatusBadRequest,
		"/media?undescribed=maybe":           http.StatusBadRequest,
		"/media?limit=0":                     http.StatusBadRequest,
		"/media?since=yesterday":             http.StatusBadRequest,
	} {
		if rec, _ := doJSON(t, h, "GET", target, ""); rec.Code != code {
			t.Errorf("%s: want %d, got %d", target, code, rec.Code)
		}
	}

	// Files.
	rec = getRaw(t, h, "/media/file?chat="+g+"&id=IMG1")
	if rec.Code != http.StatusOK || rec.Body.String() != "JPEGDATA" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("file: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = getRaw(t, h, "/media/file?chat="+g+"&id=VID1&frame=0")
	if rec.Code != http.StatusOK || rec.Body.String() != "FRAME0" {
		t.Fatalf("frame: %d %q", rec.Code, rec.Body.String())
	}
	for target, code := range map[string]int{
		"/media/file?chat=" + g + "&id=VID1&frame=4":          http.StatusNotFound,
		"/media/file?chat=" + g + "&id=NOPE":                  http.StatusNotFound,
		"/media/file?chat=" + otherGroup.String() + "&id=OLD": http.StatusForbidden,
		"/media/file?id=IMG1":                                 http.StatusBadRequest,
	} {
		if rec := getRaw(t, h, target); rec.Code != code {
			t.Errorf("%s: want %d, got %d", target, code, rec.Code)
		}
	}

	// Descriptions.
	rec, out = doJSON(t, h, "POST", "/media/description", `{"chat":"`+g+`","id":"IMG1","description":"A dinner menu."}`)
	if rec.Code != http.StatusOK || out["description"] != "A dinner menu." || out["described_at"] == nil {
		t.Fatalf("describe: %d %v", rec.Code, out)
	}
	_, out = doJSON(t, h, "GET", "/media?undescribed=1", "")
	items, _ = out["media"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != "VID1" {
		t.Fatalf("undescribed: %v", out)
	}
	for body, code := range map[string]int{
		`{"chat":"` + g + `","id":"IMG1","description":"  "}`:                 http.StatusBadRequest,
		`{"chat":"` + g + `","id":"NOPE","description":"x"}`:                  http.StatusNotFound,
		`{"chat":"` + otherGroup.String() + `","id":"OLD","description":"x"}`: http.StatusForbidden,
		`{"chat":"` + g + `","id":"IMG1","description":"x","extra":true}`:     http.StatusBadRequest,
	} {
		if rec, _ := doJSON(t, h, "POST", "/media/description", body); rec.Code != code {
			t.Errorf("%s: want %d, got %d", body, code, rec.Code)
		}
	}
	// The description shows up in GET /messages too.
	_, out = doJSON(t, h, "GET", "/messages?chat="+g, "")
	for _, raw := range out["messages"].([]any) {
		m := raw.(map[string]any)
		if m["id"] == "IMG1" && m["media"].(map[string]any)["description"] != "A dinner menu." {
			t.Fatalf("message summary lacks the description: %v", m)
		}
	}
}

func TestMediaFileStaysInMediaDir(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.AddMedia(ctx, store.Media{Chat: allowedGroup.String(), ID: "X", Timestamp: time.Now(), Kind: KindDocument}); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.SetMediaDownload(ctx, allowedGroup.String(), "X", store.MediaDownloaded, "", outside, store.ProcNone, nil); err != nil {
		t.Fatal(err)
	}
	if rec := getRaw(t, b.Handler(), "/media/file?chat="+allowedGroup.String()+"&id=X"); rec.Code != http.StatusForbidden {
		t.Fatalf("a path outside the media dir must not be served, got %d", rec.Code)
	}
}
