package bridge

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const testWatchdog = 3 * time.Minute

// withWatchdog turns the reply watchdog on, with a fake clock moved through the
// returned pointer. The background loop is not started (Start already ran), so the
// tests drive it with sweepWatchdog.
func withWatchdog(b *Bridge) *time.Time {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	b.Watchdog = &Watchdog{Timeout: testWatchdog, Text: "sorry", Now: func() time.Time { return now }}
	return &now
}

// advance moves the fake clock and runs one watchdog pass.
func advance(b *Bridge, now *time.Time, d time.Duration) {
	*now = now.Add(d)
	b.sweepWatchdog(context.Background())
	b.Wait()
}

func answer(t *testing.T, b *Bridge, chat types.JID, id string) {
	t.Helper()
	rec, out := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+chat.String()+`","text":"here","quote_id":"`+id+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /send: want 200, got %d %v", rec.Code, out)
	}
}

func TestWatchdogAnsweredInTime(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	now := withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	if b.pendingCount() != 1 {
		t.Fatalf("an admitted call must be pending, got %d", b.pendingCount())
	}
	*now = now.Add(time.Minute)
	answer(t, b, allowedGroup, "M1")
	if b.pendingCount() != 0 {
		t.Fatal("a /send quoting the call must clear it")
	}
	advance(b, now, 10*testWatchdog)
	if len(nt.sent) != 1 || len(wa.sent) != 1 {
		t.Fatalf("an answered call must get no retry and no apology: %d webhooks, %+v", len(nt.sent), wa.sent)
	}
}

func TestWatchdogSendWithoutQuoteKeepsPending(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M1", "/zap hi"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M2", "chatter"))
	b.Wait()
	rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+allowedGroup.String()+`","text":"unrelated"}`)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	answer(t, b, allowedGroup, "M2")
	if b.pendingCount() != 1 {
		t.Fatal("only a /send quoting the call itself clears it")
	}
}

func TestWatchdogRetryOnceWithoutQuotaOrNtfy(t *testing.T) {
	b, wa, nt, fn, _ := newMembersBridge(t, 10)
	now := withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "/zap hi"))
	b.Wait()
	advance(b, now, testWatchdog-time.Second)
	if len(nt.sent) != 1 {
		t.Fatalf("nothing happens before the timeout, got %d webhooks", len(nt.sent))
	}
	advance(b, now, time.Second)
	advance(b, now, time.Second) // a second pass in the same stage sends nothing more
	if len(nt.sent) != 2 {
		t.Fatalf("want exactly 1 retry, got %d webhooks", len(nt.sent))
	}
	first, retry := nt.sent[0], nt.sent[1]
	if first.Retry != 0 || retry.Retry != 1 || retry.ID != "M1" || retry.Chat != first.Chat ||
		retry.Text != first.Text || retry.QuotaUsed != 1 {
		t.Fatalf("the retry must be the same payload with retry=1: %+v", retry)
	}
	u, err := b.Store.GetQuota(context.Background(), bobPhone.String(), QuotaMonth(b.Policy.now()))
	if err != nil || u.Count != 1 {
		t.Fatalf("the retry must not count against the quota: %+v %v", u, err)
	}
	if n := len(fn.all()); n != 1 {
		t.Fatalf("the retry must not send a second ntfy notice, got %d", n)
	}
	if len(wa.sent) != 0 {
		t.Fatalf("no message before the second timeout, got %+v", wa.sent)
	}
}

func TestWatchdogApologyOnceThenLateAnswer(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	now := withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	advance(b, now, testWatchdog)
	advance(b, now, testWatchdog)
	if len(wa.sent) != 1 || wa.sent[0].text != "sorry" || wa.sent[0].chat != allowedGroup ||
		wa.sent[0].quote == nil || wa.sent[0].quote.ID != "M1" {
		t.Fatalf("want one apology quoting the call, got %+v", wa.sent)
	}
	last := wa.reactions[len(wa.reactions)-1]
	if last.id != "M1" || last.emoji != "" {
		t.Fatalf("the apology must clear the pending reaction, got %+v", last)
	}
	if b.pendingCount() != 0 {
		t.Fatal("the call must be dropped after the apology")
	}
	advance(b, now, 10*testWatchdog)
	if len(wa.sent) != 1 || len(nt.sent) != 2 {
		t.Fatalf("the apology is sent once: %+v, %d webhooks", wa.sent, len(nt.sent))
	}
	answer(t, b, allowedGroup, "M1")
	if len(wa.sent) != 2 || wa.sent[1].text != "here" || wa.sent[1].quote.ID != "M1" {
		t.Fatalf("a late answer must still go through, got %+v", wa.sent)
	}
}

func TestWatchdogDM(t *testing.T) {
	b, wa, nt := newDMBridge(t)
	now := withWatchdog(b)
	b.HandleMessage(context.Background(), dmMsg(aliceLID, "Q1", "/zap remind me", false))
	b.Wait()
	advance(b, now, testWatchdog)
	if len(nt.sent) != 2 || nt.sent[1].Retry != 1 {
		t.Fatalf("want a DM retry, got %+v", nt.sent)
	}
	// The DM call is stored under the phone JID; answering by it clears the call.
	answer(t, b, alicePhone, "Q1")
	advance(b, now, testWatchdog)
	if len(wa.sent) != 1 || wa.sent[0].text != "here" {
		t.Fatalf("an answered DM call gets no apology, got %+v", wa.sent)
	}
}

func TestWatchdogDropsChatNoLongerServed(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	now := withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	b.Policy.Allow = JIDSet{}
	b.Policy.ForgetAll()
	advance(b, now, testWatchdog)
	advance(b, now, testWatchdog)
	if len(nt.sent) != 1 || len(wa.sent) != 0 || b.pendingCount() != 0 {
		t.Fatalf("a chat no longer served gets nothing: %d webhooks, %+v", len(nt.sent), wa.sent)
	}
}

func TestWatchdogIgnoresRefusalsAndNonTriggers(t *testing.T) {
	b, _, _, _, _ := newMembersBridge(t, 1)
	withWatchdog(b)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "just talking"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M2", "/zap one"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M3", "/zap over quota"))
	b.HandleMessage(context.Background(), textMsg(otherGroup, bobPhone, "M4", "/zap not served"))
	b.Wait()
	if b.pendingCount() != 1 {
		t.Fatalf("only the admitted call is tracked, got %d", b.pendingCount())
	}
}

func TestWatchdogBounded(t *testing.T) {
	b, _, _ := newTestBridge(t)
	now := withWatchdog(b)
	b.Watchdog.MaxPending = 2
	for _, id := range []string{"M1", "M2", "M3"} {
		*now = now.Add(time.Second)
		b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, id, "/zap "+id))
		b.Wait()
	}
	if b.pendingCount() != 2 {
		t.Fatalf("want 2 pending, got %d", b.pendingCount())
	}
	b.pendingMu.Lock()
	_, oldest := b.pending[pendingKey(allowedGroup.String(), "M1")]
	b.pendingMu.Unlock()
	if oldest {
		t.Fatal("the oldest call must be the one dropped")
	}
}

func TestWatchdogOffByDefault(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	b.sweepWatchdog(context.Background())
	b.Wait()
	if b.pendingCount() != 0 || len(nt.sent) != 1 || len(wa.sent) != 0 {
		t.Fatal("without a watchdog nothing is tracked or re-sent")
	}
	b.Watchdog = &Watchdog{}
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M2", "/zap hi"))
	b.Wait()
	if b.pendingCount() != 0 {
		t.Fatal("a zero timeout is off")
	}
}
