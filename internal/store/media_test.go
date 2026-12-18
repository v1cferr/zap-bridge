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
	add := func(chat, id, kind, hash string) {
		t.Helper()
		if ok, err := s.AddMedia(ctx, Media{Chat: chat, ID: id, Timestamp: base, Kind: kind, FileSHA256: hash}); err != nil || !ok {
			t.Fatalf("AddMedia %s = %v, %v", id, ok, err)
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
	add("g1@g.us", "S1", "sticker", "aa")
	add("g2@g.us", "S2", "sticker", "aa") // same sticker, another chat
	add("g1@g.us", "S3", "sticker", "bb") // another sticker
	add("g1@g.us", "S4", "sticker", "")   // no hash: never shared
	add("g1@g.us", "V1", "video", "aa")   // not a shared kind
	// Same file, but it already has its own description (imported with one).
	if _, err := s.AddMedia(ctx, Media{Chat: "g1@g.us", ID: "S5", Timestamp: base, Kind: "sticker", FileSHA256: "aa",
		Description: "already described", DescribedAt: base}); err != nil {
		t.Fatal(err)
	}

	shared, err := s.SetDescription(ctx, "g1@g.us", "S1", "a cat waving", base.Add(time.Hour))
	if err != nil || shared != 1 {
		t.Fatalf("SetDescription shared = %d, %v; want 1 (S2)", shared, err)
	}
	for id, want := range map[string]string{"S1": "a cat waving", "S3": "", "S4": "", "V1": "", "S5": "already described"} {
		if got := desc("g1@g.us", id); got != want {
			t.Errorf("%s description = %q, want %q", id, got, want)
		}
	}
	if got := desc("g2@g.us", "S2"); got != "a cat waving" {
		t.Errorf("S2 description = %q", got)
	}

	// A new item of a described file arrives described, with the latest description.
	add("g3@g.us", "S6", "sticker", "aa")
	m, _ := s.GetMedia(ctx, "g3@g.us", "S6")
	if m.Description != "a cat waving" || !m.DescribedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("S6 = %q at %v", m.Description, m.DescribedAt)
	}
	add("g3@g.us", "I1", "image", "aa") // images share with stickers of the same bytes
	if got := desc("g3@g.us", "I1"); got != "a cat waving" {
		t.Errorf("I1 description = %q", got)
	}
	add("g3@g.us", "V2", "video", "aa")
	if got := desc("g3@g.us", "V2"); got != "" {
		t.Errorf("V2 description = %q, videos do not share", got)
	}
	add("g3@g.us", "S7", "sticker", "cc")
	if got := desc("g3@g.us", "S7"); got != "" {
		t.Errorf("S7 description = %q", got)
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
