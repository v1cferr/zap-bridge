package bridge

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/v1cferr/zap-bridge/internal/store"
)

func importBody(chat, id, kind, mime, fileName, path string) string {
	return fmt.Sprintf(`{"chat":%q,"id":%q,"sender":%q,"timestamp":1700000000,"kind":%q,"mime":%q,"file_name":%q,"path":%q}`,
		chat, id, bobPhone.String(), kind, mime, fileName, path)
}

func writeFile(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMediaImport(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	root := t.TempDir()
	b.Media.ImportRoot = root
	kicks := 0
	b.Media.OnQueued = func() { kicks++ }
	g := allowedGroup.String()
	h := b.Handler()

	// A ZapFast cache file: <sender_jid_with_underscores>-<msgid>.<ext>.
	src := writeFile(t, filepath.Join(root, "Media", "5511922222222_s.whatsapp.net-3EB0AAA.jpg"), "CACHED")
	rec, out := doJSON(t, h, "POST", "/media/import", importBody(g, "3EB0AAA", KindImage, "", "", src))
	if rec.Code != http.StatusOK || out["status"] != store.MediaDownloaded || out["mime"] != "image/jpeg" || out["size"] != float64(6) {
		t.Fatalf("import: %d %v", rec.Code, out)
	}
	dst := out["path"].(string)
	if dst != filepath.Join(b.Media.Dir, g, "3EB0AAA.jpg") {
		t.Fatalf("imported to %s", dst)
	}
	if data, _ := os.ReadFile(dst); string(data) != "CACHED" {
		t.Fatalf("copied content %q", data)
	}
	checkMode(t, dst, 0o600)
	if _, err := os.Stat(src); err != nil {
		t.Fatal("the source file must be left in place")
	}

	// Idempotent for a downloaded item.
	writeFile(t, src, "CHANGED")
	doJSON(t, h, "POST", "/media/import", importBody(g, "3EB0AAA", KindImage, "", "", src))
	if data, _ := os.ReadFile(dst); string(data) != "CACHED" {
		t.Fatal("re-importing a downloaded item must not overwrite it")
	}

	// Audio is queued for processing; the document keeps its name and extension.
	voice := writeFile(t, filepath.Join(root, "x-VOICE1.opus"), "OPUS")
	if _, out := doJSON(t, h, "POST", "/media/import", importBody(g, "VOICE1", KindAudio, "audio/ogg; codecs=opus", "", voice)); out["processing"] != store.ProcQueued {
		t.Fatalf("audio import: %v", out)
	}
	if kicks != 1 {
		t.Fatalf("want the processor woken once, got %d", kicks)
	}
	doc := writeFile(t, filepath.Join(root, "x-DOC1.bin"), "DOCX")
	if _, out := doJSON(t, h, "POST", "/media/import", importBody(g, "DOC1", KindDocument, "", "Ata.docx", doc)); filepath.Ext(out["path"].(string)) != ".docx" {
		t.Fatalf("document import: %v", out)
	}

	// An item whose download failed is replaced by the import.
	dl.err = fmt.Errorf("%w: 403", ErrMediaExpired)
	doJSON(t, h, "POST", "/media/fetch", fetchBody(t, g, "OLD1", imageMessage("", 8)))
	cached := writeFile(t, filepath.Join(root, "x-OLD1.jpg"), "FULL")
	if _, out := doJSON(t, h, "POST", "/media/import", importBody(g, "OLD1", KindImage, "", "", cached)); out["status"] != store.MediaDownloaded ||
		filepath.Base(out["path"].(string)) != "OLD1.jpg" {
		t.Fatalf("import over an expired item: %v", out)
	}
	if dl.calls != 1 {
		t.Fatal("import must not download")
	}
}

func TestMediaImportRefusals(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	root := t.TempDir()
	g := allowedGroup.String()
	h := b.Handler()
	inside := writeFile(t, filepath.Join(root, "ok.jpg"), "X")

	// Disabled by default.
	if rec, _ := doJSON(t, h, "POST", "/media/import", importBody(g, "A", KindImage, "", "", inside)); rec.Code != http.StatusForbidden {
		t.Fatalf("import without import_root: want 403, got %d", rec.Code)
	}
	b.Media.ImportRoot = root
	b.Media.MaxBytes = 4

	outside := writeFile(t, filepath.Join(t.TempDir(), "secret.jpg"), "SECRET")
	link := filepath.Join(root, "link.jpg")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	big := writeFile(t, filepath.Join(root, "big.jpg"), "TOO BIG")
	for name, c := range map[string]struct {
		body string
		code int
	}{
		"outside":        {importBody(g, "A", KindImage, "", "", outside), http.StatusForbidden},
		"dot-dot":        {importBody(g, "A", KindImage, "", "", root+"/../"+filepath.Base(filepath.Dir(outside))+"/secret.jpg"), http.StatusForbidden},
		"symlink out":    {importBody(g, "A", KindImage, "", "", link), http.StatusForbidden},
		"relative":       {importBody(g, "A", KindImage, "", "", "ok.jpg"), http.StatusBadRequest},
		"directory":      {importBody(g, "A", KindImage, "", "", root), http.StatusBadRequest},
		"missing":        {importBody(g, "A", KindImage, "", "", filepath.Join(root, "nope.jpg")), http.StatusNotFound},
		"too large":      {importBody(g, "A", KindImage, "", "", big), http.StatusRequestEntityTooLarge},
		"bad kind":       {importBody(g, "A", "text", "", "", inside), http.StatusBadRequest},
		"inactive group": {importBody(otherGroup.String(), "A", KindImage, "", "", inside), http.StatusForbidden},
		"no id":          {importBody(g, "", KindImage, "", "", inside), http.StatusBadRequest},
	} {
		if rec, out := doJSON(t, h, "POST", "/media/import", c.body); rec.Code != c.code {
			t.Errorf("%s: want %d, got %d %v", name, c.code, rec.Code, out)
		}
	}
	if list, _ := b.Store.ListMedia(t.Context(), store.MediaQuery{Limit: 10}); len(list) != 0 {
		t.Fatalf("refused imports must record nothing, got %+v", list)
	}
}
