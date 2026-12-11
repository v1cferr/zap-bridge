package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestQuota(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	const who, dec, jan = "5511911111111@s.whatsapp.net", "2026-12", "2027-01"

	for want := 1; want <= 2; want++ {
		n, ok, err := s.ConsumeQuota(ctx, who, dec, "Alice", 2)
		if err != nil || !ok || n != want {
			t.Fatalf("call %d: n=%d ok=%v err=%v", want, n, ok, err)
		}
	}
	if n, ok, err := s.ConsumeQuota(ctx, who, dec, "", 2); err != nil || ok || n != 2 {
		t.Fatalf("call over the quota: n=%d ok=%v err=%v", n, ok, err)
	}
	if n, ok, err := s.ConsumeQuota(ctx, who, jan, "Alice", 2); err != nil || !ok || n != 1 {
		t.Fatalf("a new month starts from zero: n=%d ok=%v err=%v", n, ok, err)
	}

	for i, want := range []bool{true, false} {
		if first, err := s.MarkQuotaWarned(ctx, who, dec); err != nil || first != want {
			t.Fatalf("warn %d: first=%v err=%v", i, first, err)
		}
	}

	list, err := s.ListQuota(ctx, dec)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}
	if u := list[0]; u.Sender != who || u.Name != "Alice" || u.Count != 2 || !u.Warned {
		t.Fatalf("an empty name must not erase the stored one: %+v", u)
	}

	if ok, err := s.ResetQuota(ctx, who, dec); err != nil || !ok {
		t.Fatalf("reset: %v %v", ok, err)
	}
	if ok, err := s.ResetQuota(ctx, who, dec); err != nil || ok {
		t.Fatalf("second reset must find nothing: %v %v", ok, err)
	}
	if u, err := s.GetQuota(ctx, who, dec); err != nil || u.Count != 0 || u.Warned {
		t.Fatalf("after reset: %+v %v", u, err)
	}
	if u, err := s.GetQuota(ctx, who, jan); err != nil || u.Count != 1 {
		t.Fatalf("reset must not touch other months: %+v %v", u, err)
	}
}
