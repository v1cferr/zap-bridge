package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSaveGetList(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	base := time.Unix(1_700_000_000, 0).UTC()
	for i, id := range []string{"A", "B", "C"} {
		m := Message{Chat: "g1@g.us", ID: id, Sender: "1@s.whatsapp.net", Timestamp: base.Add(time.Duration(i) * time.Minute), Text: id, Kind: "text"}
		if err := s.Save(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// Duplicate keeps the first copy.
	if err := s.Save(ctx, Message{Chat: "g1@g.us", ID: "A", Sender: "x", Timestamp: base, Text: "changed", Kind: "text"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, Message{Chat: "g2@g.us", ID: "Z", Sender: "x", Timestamp: base, Kind: "text"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.Get(ctx, "g1@g.us", "A")
	if err != nil || got.Text != "A" || !got.Timestamp.Equal(base) {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if _, err := s.Get(ctx, "g1@g.us", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	list, err := s.List(ctx, ListQuery{Chat: "g1@g.us", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "B" || list[1].ID != "C" {
		t.Fatalf("latest two oldest-first, got %+v", list)
	}
	list, err = s.List(ctx, ListQuery{Chat: "g1@g.us", Since: base, Limit: 10})
	if err != nil || len(list) != 2 {
		t.Fatalf("since filter, got %d, %v", len(list), err)
	}
	list, err = s.List(ctx, ListQuery{Limit: 10})
	if err != nil || len(list) != 4 {
		t.Fatalf("no chat filter, got %d, %v", len(list), err)
	}
}
