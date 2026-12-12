package bridge

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func testWebhook(url string) *Webhook {
	w := NewWebhook(url, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.Backoff = time.Millisecond
	w.Attempts = 3
	return w
}

func TestWebhookRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	var got TriggerPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()

	p := TriggerPayload{Chat: "g@g.us", ID: "M1", Text: "/zap hi"}
	if err := testWebhook(srv.URL).Send(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || got.ID != "M1" || got.Text != "/zap hi" {
		t.Fatalf("calls=%d payload=%+v", calls.Load(), got)
	}
}

func TestWebhookGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if err := testWebhook(srv.URL).Send(context.Background(), TriggerPayload{}); err == nil {
		t.Fatal("want error")
	}
	if calls.Load() != 3 {
		t.Fatalf("want 3 tries, got %d", calls.Load())
	}
}

func TestWebhookDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	if err := testWebhook(srv.URL).Send(context.Background(), TriggerPayload{}); err == nil {
		t.Fatal("want error")
	}
	if calls.Load() != 1 {
		t.Fatalf("4xx must not be retried, got %d calls", calls.Load())
	}
}
