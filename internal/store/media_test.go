package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMediaTable(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	base := time.Unix(1_700_000_000, 0).UTC()

	m := Media{Chat: "g1@g.us", ID: "A", Sender: "1@s.whatsapp.net", Timestamp: base, Kind: "audio",
		Mime: "audio/ogg; codecs=opus", Size: 1234, Raw: []byte{1, 2, 3}}
	added, err := s.AddMedia(ctx, m)
	if err != nil || !added {
		t.Fatalf("AddMedia = %v, %v", added, err)
	}
	// A second add of the same key is a no-op and keeps the first copy.
	if added, err := s.AddMedia(ctx, Media{Chat: "g1@g.us", ID: "A", Timestamp: base, Kind: "image"}); err != nil || added {
		t.Fatalf("duplicate AddMedia = %v, %v", added, err)
	}
	got, err := s.GetMedia(ctx, "g1@g.us", "A")
	if err != nil || got.Kind != "audio" || got.Status != MediaPending || got.Processing != ProcNone ||
		string(got.Raw) != "\x01\x02\x03" || len(got.Frames) != 0 {
		t.Fatalf("GetMedia = %+v, %v", got, err)
	}
	if _, err := s.GetMedia(ctx, "g1@g.us", "nope"); !errors.Is(err, ErrMediaNotFound) {
		t.Fatalf("want ErrMediaNotFound, got %v", err)
	}
	if _, err := s.SetDescription(ctx, "g1@g.us", "nope", "x", base); !errors.Is(err, ErrMediaNotFound) {
		t.Fatalf("update of a missing item: want ErrMediaNotFound, got %v", err)
	}

	pending, err := s.PendingMedia(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("PendingMedia = %d, %v", len(pending), err)
	}
	if err := s.SetMediaDownload(ctx, "g1@g.us", "A", MediaDownloaded, "", "/x/A.ogg", ProcQueued, nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.NextQueued(ctx)
	if err != nil || next.ID != "A" || next.Path != "/x/A.ogg" || next.Raw != nil {
		t.Fatalf("NextQueued = %+v, %v", next, err)
	}
	if err := s.SetProcessing(ctx, "g1@g.us", "A", ProcRunning, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextQueued(ctx); !errors.Is(err, ErrMediaNotFound) {
		t.Fatalf("running items are not queued, got %v", err)
	}
	if err := s.RequeueInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if next, err := s.NextQueued(ctx); err != nil || next.ID != "A" {
		t.Fatalf("interrupted item must be queued again, got %+v, %v", next, err)
	}
	if err := s.FinishProcessing(ctx, "g1@g.us", "A", ProcDone, "", "olá", []string{"/x/0.jpg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDescription(ctx, "g1@g.us", "A", "a voice note", base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetMedia(ctx, "g1@g.us", "A")
	if got.Transcript != "olá" || len(got.Frames) != 1 || got.Description != "a voice note" ||
		!got.DescribedAt.Equal(base.Add(time.Hour)) || got.Processing != ProcDone {
		t.Fatalf("after processing: %+v", got)
	}

	for i, id := range []string{"B", "C"} {
		if _, err := s.AddMedia(ctx, Media{Chat: "g1@g.us", ID: id, Timestamp: base.Add(time.Duration(i+1) * time.Minute), Kind: "image"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddMedia(ctx, Media{Chat: "g2@g.us", ID: "Z", Timestamp: base, Kind: "image", Status: MediaExpired}); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListMedia(ctx, MediaQuery{Chat: "g1@g.us", Limit: 2})
	if err != nil || len(list) != 2 || list[0].ID != "B" || list[1].ID != "C" {
		t.Fatalf("latest two oldest-first, got %+v, %v", list, err)
	}
	if list, _ := s.ListMedia(ctx, MediaQuery{Undescribed: true, Limit: 10}); len(list) != 3 {
		t.Fatalf("undescribed: want 3, got %d", len(list))
	}
	if list, _ := s.ListMedia(ctx, MediaQuery{Status: MediaExpired, Limit: 10}); len(list) != 1 || list[0].ID != "Z" {
		t.Fatalf("status filter: got %+v", list)
	}
	if list, _ := s.ListMedia(ctx, MediaQuery{Since: base, Limit: 10}); len(list) != 2 {
		t.Fatalf("since filter: want 2, got %d", len(list))
	}
}

func TestDescriptionSharedByHash(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	base := time.Unix(1_700_000_000, 0).UTC()
	// add records an item and, unless failed, marks it downloaded with a verified hash.
	add := func(chat, id, kind, hash string, failed bool) {
		t.Helper()
		if ok, err := s.AddMedia(ctx, Media{Chat: chat, ID: id, Timestamp: base, Kind: kind, FileSHA256: hash}); err != nil || !ok {
			t.Fatalf("AddMedia %s = %v, %v", id, ok, err)
		}
		if failed {
			if err := s.SetMediaDownload(ctx, chat, id, MediaFailed, "boom", "", ProcNone, nil); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := s.SetMediaDownload(ctx, chat, id, MediaDownloaded, "", "/x/"+id, ProcNone, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetVerifiedHash(ctx, chat, id, hash); err != nil {
			t.Fatal(err)
		}
	}
	desc := func(chat, id string) string {
		t.Helper()
		m, err := s.GetMedia(ctx, chat, id)
		if err != nil {
			t.Fatal(err)
		}
		return m.Description
	}
	add("g1@g.us", "S1", "sticker", "aa", false)
	add("g1@g.us", "S2", "sticker", "aa", false) // same sticker, same chat
	add("g2@g.us", "X1", "sticker", "aa", false) // same sticker, another chat: never shared
	add("g1@g.us", "S3", "sticker", "bb", false) // another sticker
	add("g1@g.us", "S4", "sticker", "", false)   // no hash: never shared
	add("g1@g.us", "V1", "video", "aa", false)   // not a shared kind
	add("g1@g.us", "F1", "sticker", "aa", true)  // download failed: hash not verified
	// Same file, but it already has its own description.
	add("g1@g.us", "S5", "sticker", "aa", false)
	if _, err := s.SetDescription(ctx, "g1@g.us", "S5", "already described", base); err != nil {
		t.Fatal(err)
	}
	// That description already reached S1 and S2: describe them again on purpose.
	for _, id := range []string{"S1", "S2"} {
		if err := s.exec(ctx, `UPDATE media SET description = '' WHERE chat = 'g1@g.us' AND id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}

	shared, err := s.SetDescription(ctx, "g1@g.us", "S1", "a cat waving", base.Add(time.Hour))
	if err != nil || shared != 1 {
		t.Fatalf("SetDescription shared = %d, %v; want 1 (S2)", shared, err)
	}
	for id, want := range map[string]string{
		"S1": "a cat waving", "S2": "a cat waving", "S3": "", "S4": "", "V1": "", "F1": "", "S5": "already described",
	} {
		if got := desc("g1@g.us", id); got != want {
			t.Errorf("%s description = %q, want %q", id, got, want)
		}
	}
	if got := desc("g2@g.us", "X1"); got != "" {
		t.Errorf("a description crossed chats: X1 = %q", got)
	}

	// A new download of a described file in the same chat arrives described, with the
	// latest description; in another chat it does not.
	add("g1@g.us", "S6", "sticker", "aa", false)
	m, _ := s.GetMedia(ctx, "g1@g.us", "S6")
	if m.Description != "a cat waving" || !m.DescribedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("S6 = %q at %v", m.Description, m.DescribedAt)
	}
	add("g1@g.us", "I1", "image", "aa", false) // images share with stickers of the same bytes
	if got := desc("g1@g.us", "I1"); got != "a cat waving" {
		t.Errorf("I1 description = %q", got)
	}
	add("g3@g.us", "S7", "sticker", "aa", false)
	if got := desc("g3@g.us", "S7"); got != "" {
		t.Errorf("a description crossed chats: S7 = %q", got)
	}
	// Recording an item is not enough: the announced hash is not trusted.
	if _, err := s.AddMedia(ctx, Media{Chat: "g1@g.us", ID: "P1", Timestamp: base, Kind: "sticker", FileSHA256: "aa"}); err != nil {
		t.Fatal(err)
	}
	if got := desc("g1@g.us", "P1"); got != "" {
		t.Errorf("a pending item inherited a description: %q", got)
	}
	add("g1@g.us", "F2", "sticker", "aa", true)
	if got := desc("g1@g.us", "F2"); got != "" {
		t.Errorf("a failed item inherited a description: %q", got)
	}
}

// The description cache must use the (chat, file_sha256) index, not scan the table.
func TestDescriptionCacheUsesIndex(t *testing.T) {
	s := openTest(t)
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT 1 FROM media WHERE chat = ? AND file_sha256 = ? AND file_sha256 <> ''`, "g", "aa")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if got := strings.Join(plan, "; "); !strings.Contains(got, "media_chat_sha256") {
		t.Fatalf("query plan does not use media_chat_sha256: %s", got)
	}
}

func TestMediaMigrationAddsColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "messages.db")
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	// mediaSchema is the table as it first shipped; migrateMedia adds the later columns.
	if strings.Contains(mediaSchema, "file_sha256") {
		t.Fatal("mediaSchema must stay the original table")
	}
	if _, err := db.Exec(mediaSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO media (chat, id, timestamp, kind, status) VALUES ('g@g.us', 'OLD', 1, 'image', 'downloaded')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	m, err := s.GetMedia(ctx, "g@g.us", "OLD")
	if err != nil || m.FileSHA256 != "" || m.Animated {
		t.Fatalf("old row = %+v, %v", m, err)
	}
	if err := s.SetAnimated(ctx, "g@g.us", "OLD", true); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	// Opening again is a no-op.
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.GetMedia(ctx, "g@g.us", "OLD"); !m.Animated {
		t.Fatal("animated lost")
	}
}
