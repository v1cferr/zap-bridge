package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

var (
	carolPhone = types.NewJID("5511944444444", types.DefaultUserServer)
	carolLID   = types.NewJID("94444444444444", types.HiddenUserServer)
)

type ntfyMsg struct{ Topic, Title, Message string }

type fakeNtfy struct {
	mu   sync.Mutex
	msgs []ntfyMsg
}

func (f *fakeNtfy) all() []ntfyMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ntfyMsg(nil), f.msgs...)
}

// newMembersBridge is newTestBridge under SenderModeMembers: ownerPhone is the owner,
// Alice is trusted, everyone else is a member with the given quota. The clock starts
// on 2026-12-15 in São Paulo and can be moved through *now.
func newMembersBridge(t *testing.T, quota int) (*Bridge, *fakeWA, *fakeNotifier, *fakeNtfy, *time.Time) {
	t.Helper()
	b, wa, nt := newTestBridge(t)
	b.Policy.Owner, _ = ParseJIDSet([]string{ownerPhone.String()})
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, quotaZone)
	b.Policy.Now = func() time.Time { return now }
	b.SenderPolicy, b.MonthlyQuota, b.QuotaText = SenderModeMembers, quota, "acabou"
	wa.alts = map[types.JID]types.JID{carolLID: carolPhone, carolPhone: carolLID}

	fn := &fakeNtfy{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m ntfyMsg
		if err := json.NewDecoder(r.Body).Decode(&struct {
			Topic   *string `json:"topic"`
			Title   *string `json:"title"`
			Message *string `json:"message"`
		}{&m.Topic, &m.Title, &m.Message}); err != nil {
			t.Errorf("ntfy body: %v", err)
		}
		fn.mu.Lock()
		fn.msgs = append(fn.msgs, m)
		fn.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	topic := filepath.Join(t.TempDir(), "ntfy_topic")
	if err := os.WriteFile(topic, []byte("secret-topic\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	b.Ntfy = &Ntfy{Server: srv.URL, TopicFile: topic, Client: srv.Client()}
	return b, wa, nt, fn, &now
}

func TestMembersPolicyLetsAnyMemberCall(t *testing.T) {
	b, _, nt, fn, _ := newMembersBridge(t, 10)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "/zap what time is it"))
	b.HandleMessage(context.Background(), textMsg(otherGroup, bobPhone, "M2", "/zap not served"))
	b.Wait()
	if len(nt.sent) != 1 {
		t.Fatalf("want 1 webhook, got %d", len(nt.sent))
	}
	p := nt.sent[0]
	if p.SenderRole != RoleMember || p.QuotaUsed != 1 || p.SenderName != "Alice" {
		t.Fatalf("unexpected payload: %+v", p)
	}
	msgs := fn.all()
	if len(msgs) != 1 {
		t.Fatalf("want 1 notification, got %+v", msgs)
	}
	if m := msgs[0]; m.Topic != "secret-topic" || m.Title != "Zapfast: /zap de Alice" ||
		m.Message != "Family · 1/10 no mês · /zap what time is it" {
		t.Fatalf("unexpected notification: %+v", m)
	}
}

func TestAllowlistPolicyUnchanged(t *testing.T) {
	b, _, nt, fn, _ := newMembersBridge(t, 10)
	b.SenderPolicy = SenderModeAllowlist
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "/zap hi"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M2", "/zap hi"))
	b.Wait()
	if len(nt.sent) != 1 || nt.sent[0].SenderRole != RoleTrusted || nt.sent[0].QuotaUsed != 0 {
		t.Fatalf("only Alice may call under the allowlist: %+v", nt.sent)
	}
	if len(fn.all()) != 0 {
		t.Fatal("the allowlist policy sends no notifications")
	}
}

func TestOwnerHasNoQuotaAndNoNotification(t *testing.T) {
	b, wa, nt, fn, _ := newMembersBridge(t, 1)
	for _, id := range []string{"O1", "O2", "O3"} {
		b.HandleMessage(context.Background(), textMsg(allowedGroup, ownerPhone, id, "/zap again"))
	}
	b.Wait()
	if len(nt.sent) != 3 || nt.sent[0].SenderRole != RoleOwner || nt.sent[2].QuotaUsed != 0 {
		t.Fatalf("the owner has no quota: %+v", nt.sent)
	}
	if len(fn.all()) != 0 || len(wa.sent) != 0 {
		t.Fatal("the owner is never notified about nor warned")
	}
}

func TestTrustedHasNoQuotaButIsNotified(t *testing.T) {
	b, _, nt, fn, _ := newMembersBridge(t, 1)
	for _, id := range []string{"A1", "A2"} {
		b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, id, "/zap "+strings.Repeat("x", 300)))
	}
	b.Wait()
	if len(nt.sent) != 2 || nt.sent[1].SenderRole != RoleTrusted || nt.sent[1].QuotaUsed != 0 {
		t.Fatalf("a trusted sender has no quota: %+v", nt.sent)
	}
	msgs := fn.all()
	if len(msgs) != 2 {
		t.Fatalf("want 2 notifications, got %d", len(msgs))
	}
	body := msgs[0].Message
	if !strings.HasPrefix(body, "Family · /zap xxx") || strings.Contains(body, "no mês") ||
		len([]rune(strings.TrimPrefix(body, "Family · "))) != ntfyTextLimit || !strings.HasSuffix(body, "…") {
		t.Fatalf("a trusted notification has no count and at most %d characters: %q", ntfyTextLimit, body)
	}
}

func TestQuotaExhaustedWarnsOnceThenSilent(t *testing.T) {
	b, wa, nt, fn, _ := newMembersBridge(t, 10)
	for i := 1; i <= 12; i++ {
		b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "B"+string(rune('A'+i)), "/zap call"))
		b.Wait()
	}
	if len(nt.sent) != 10 || nt.sent[9].QuotaUsed != 10 {
		t.Fatalf("want 10 webhooks, the last at 10/10; got %d", len(nt.sent))
	}
	if len(wa.sent) != 1 || wa.sent[0].text != "acabou" || wa.sent[0].quote == nil || wa.sent[0].quote.ID != "BL" {
		t.Fatalf("the 11th call gets the quota reply quoting it, the 12th nothing: %+v", wa.sent)
	}
	msgs := fn.all()
	if len(msgs) != 11 {
		t.Fatalf("want 10 call notifications and 1 over-quota one, got %d", len(msgs))
	}
	if m := msgs[10]; m.Title != "Zapfast: Alice passou do limite" || m.Message != "Family · 10/10 no mês · /zap call" {
		t.Fatalf("unexpected over-quota notification: %+v", m)
	}
}

func TestQuotaResetsOnNewMonth(t *testing.T) {
	b, wa, nt, _, now := newMembersBridge(t, 1)
	*now = time.Date(2026, 12, 31, 23, 59, 0, 0, quotaZone)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "D1", "/zap dec"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "D2", "/zap dec again"))
	b.Wait()
	// 02:30 UTC on Jan 1 is still Dec 31 in São Paulo.
	*now = time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "D3", "/zap still dec"))
	b.Wait()
	if len(nt.sent) != 1 || len(wa.sent) != 1 {
		t.Fatalf("December allows one call: %d webhooks, %d replies", len(nt.sent), len(wa.sent))
	}
	*now = time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "J1", "/zap jan"))
	b.Wait()
	if len(nt.sent) != 2 || nt.sent[1].QuotaUsed != 1 {
		t.Fatalf("January starts a new quota: %+v", nt.sent)
	}
}

func TestQuotaFollowsThePersonAcrossLID(t *testing.T) {
	b, _, nt, _, _ := newMembersBridge(t, 2)
	// One call by phone JID, one by LID with the phone as SenderAlt, one by bare LID
	// resolved through the LID store: one person, one quota.
	b.HandleMessage(context.Background(), textMsg(allowedGroup, carolPhone, "C1", "/zap one"))
	viaAlt := textMsg(allowedGroup, carolLID, "C2", "/zap two")
	viaAlt.Info.SenderAlt = carolPhone
	b.HandleMessage(context.Background(), viaAlt)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, carolLID, "C3", "/zap three"))
	b.Wait()
	if len(nt.sent) != 2 || nt.sent[1].QuotaUsed != 2 {
		t.Fatalf("the LID must share the phone JID's quota: %+v", nt.sent)
	}
	usage, err := b.Store.ListQuota(context.Background(), "2026-12")
	if err != nil || len(usage) != 1 || usage[0].Sender != carolPhone.String() {
		t.Fatalf("usage must be keyed by the phone JID: %v %+v", err, usage)
	}
}

func TestNoNtfyWithoutTopicFile(t *testing.T) {
	b, _, nt, fn, _ := newMembersBridge(t, 10)
	b.Ntfy = nil
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "/zap hi"))
	b.Wait()
	if len(nt.sent) != 1 || len(fn.all()) != 0 {
		t.Fatal("without ntfy the call still reaches the webhook and nothing is published")
	}
}

func TestNtfyErrorsHideTheTopic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	topic := filepath.Join(t.TempDir(), "topic")
	_ = os.WriteFile(topic, []byte("secret-topic"), 0o400)
	err := (&Ntfy{Server: srv.URL, TopicFile: topic}).Publish(context.Background(), "t", "m")
	if err == nil || strings.Contains(err.Error(), "secret-topic") {
		t.Fatalf("want an error without the topic, got %v", err)
	}
	err = (&Ntfy{Server: srv.URL, TopicFile: filepath.Join(t.TempDir(), "missing")}).Publish(context.Background(), "t", "m")
	if err == nil {
		t.Fatal("a missing topic file must fail")
	}
}

func TestQuotaMonth(t *testing.T) {
	for in, want := range map[time.Time]string{
		time.Date(2027, 1, 1, 2, 59, 0, 0, time.UTC): "2026-12",
		time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC):  "2027-01",
	} {
		if got := QuotaMonth(in); got != want {
			t.Errorf("QuotaMonth(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestQuotaAPI(t *testing.T) {
	b, _, nt, _, _ := newMembersBridge(t, 1)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, carolPhone, "C1", "/zap one"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "B1", "/zap one"))
	b.Wait()
	h := b.Handler()

	rec, body := doJSON(t, h, http.MethodGet, "/quota", "")
	usage, _ := body["usage"].([]any)
	if rec.Code != http.StatusOK || body["month"] != "2026-12" || body["monthly_quota"] != float64(1) ||
		body["sender_policy"] != SenderModeMembers || len(usage) != 2 {
		t.Fatalf("GET /quota: %d %v", rec.Code, body)
	}
	if rec, body = doJSON(t, h, http.MethodGet, "/quota?month=2026-11", ""); rec.Code != http.StatusOK || len(body["usage"].([]any)) != 0 {
		t.Fatalf("an empty month: %d %v", rec.Code, body)
	}
	if rec, _ = doJSON(t, h, http.MethodGet, "/quota?month=2026-13", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("a bad month must be refused, got %d", rec.Code)
	}

	// Reset by LID: it resolves to Carol's phone JID, under which the usage is kept.
	rec, body = doJSON(t, h, http.MethodPost, "/quota/reset", `{"sender":"`+carolLID.String()+`"}`)
	if rec.Code != http.StatusOK || body["sender"] != carolPhone.String() || body["reset"] != true {
		t.Fatalf("POST /quota/reset: %d %v", rec.Code, body)
	}
	b.HandleMessage(context.Background(), textMsg(allowedGroup, carolPhone, "C2", "/zap again"))
	b.Wait()
	if len(nt.sent) != 3 || nt.sent[2].QuotaUsed != 1 {
		t.Fatalf("after a reset the quota starts over: %+v", nt.sent)
	}

	for _, bad := range []string{`{}`, `{"sender":"5511"}`, `{"sender":"` + allowedGroup.String() + `"}`, `{"who":"x"}`} {
		if rec, _ := doJSON(t, h, http.MethodPost, "/quota/reset", bad); rec.Code != http.StatusBadRequest {
			t.Errorf("reset %s: want 400, got %d", bad, rec.Code)
		}
	}
}
