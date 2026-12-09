package store

import (
	"context"
	"errors"
	"path/filepath"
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
		string(got.Raw) != "\x01\x02\x03" || got.Frames != nil && len(got.Frames) != 0 {
		t.Fatalf("GetMedia = %+v, %v", got, err)
	}
	if _, err := s.GetMedia(ctx, "g1@g.us", "nope"); !errors.Is(err, ErrMediaNotFound) {
		t.Fatalf("want ErrMediaNotFound, got %v", err)
	}
	if err := s.SetDescription(ctx, "g1@g.us", "nope", "x", base); !errors.Is(err, ErrMediaNotFound) {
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
	if err := s.SetDescription(ctx, "g1@g.us", "A", "a voice note", base.Add(time.Hour)); err != nil {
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
