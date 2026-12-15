package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

var (
	allowedGroup = types.NewJID("120363000000000001", types.GroupServer)
	otherGroup   = types.NewJID("120363000000000002", types.GroupServer)
	botPhone     = types.NewJID("5511900000000", types.DefaultUserServer)
	botLID       = types.NewJID("90000000000001", types.HiddenUserServer)
	alicePhone   = types.NewJID("5511911111111", types.DefaultUserServer)
	aliceLID     = types.NewJID("91111111111111", types.HiddenUserServer)
	bobPhone     = types.NewJID("5511922222222", types.DefaultUserServer)
)

type reaction struct {
	chat, sender types.JID
	id, emoji    string
}

type sent struct {
	chat  types.JID
	text  string
	quote *store.Message
}

type fakeWA struct {
	mu        sync.Mutex
	reactions []reaction
	sent      []sent

	// members are the groups the bot is in; any other group is ErrNotInGroup.
	members map[types.JID][]types.GroupParticipant
	// alts is the LID store: phone JID <-> LID, both directions.
	alts    map[types.JID]types.JID
	lookups int
	lookErr error
}

func (f *fakeWA) GroupParticipants(_ context.Context, chat types.JID) ([]types.GroupParticipant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.lookErr != nil {
		return nil, f.lookErr
	}
	m, ok := f.members[chat]
	if !ok {
		return nil, ErrNotInGroup
	}
	return m, nil
}

func (f *fakeWA) AltJID(_ context.Context, jid types.JID) types.JID { return f.alts[jid] }

func (f *fakeWA) OwnJIDs() []types.JID { return []types.JID{botPhone, botLID} }
func (f *fakeWA) IsConnected() bool    { return true }
func (f *fakeWA) GroupName(context.Context, types.JID) string {
	return "Family"
}

func (f *fakeWA) SendText(_ context.Context, chat types.JID, text string, quote *store.Message) (types.MessageID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{chat, text, quote})
	return types.MessageID(fmt.Sprintf("SENT%d", len(f.sent))), nil
}

func (f *fakeWA) React(_ context.Context, chat, sender types.JID, id types.MessageID, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reactions = append(f.reactions, reaction{chat, sender, id, emoji})
	return nil
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []TriggerPayload
}

func (f *fakeNotifier) Send(_ context.Context, p TriggerPayload) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, p)
	return nil
}

func newTestBridge(t *testing.T) (*Bridge, *fakeWA, *fakeNotifier) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	groups, _ := ParseJIDSet([]string{allowedGroup.String()})
	// Alice is allowed by phone JID only; her LID-addressed messages match via SenderAlt.
	senders, _ := ParseJIDSet([]string{alicePhone.String()})
	wa, nt := &fakeWA{}, &fakeNotifier{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := &Bridge{
		WA: wa, Store: st, Senders: senders, Prefix: "/zap", Notifier: nt, Log: log,
		Policy: &Policy{Mode: ModeAllowlist, Allow: groups, WA: wa, Log: log},
	}
	b.Start(context.Background())
	return b, wa, nt
}

func textMsg(chat, sender types.JID, id, text string) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: chat.Server == types.GroupServer},
			ID:            id,
			PushName:      "Alice",
			Timestamp:     time.Unix(1_700_000_000, 0),
		},
		Message: &waE2E.Message{Conversation: proto.String(text)},
	}
}

func extMsg(chat, sender types.JID, id, text string, ctxInfo *waE2E.ContextInfo) *events.Message {
	evt := textMsg(chat, sender, id, text)
	evt.Message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String(text), ContextInfo: ctxInfo,
	}}
	return evt
}

func stored(t *testing.T, b *Bridge, chat types.JID) int {
	t.Helper()
	msgs, err := b.Store.List(context.Background(), store.ListQuery{Chat: chat.String(), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

func TestIgnoresMessagesOutsideAllowedGroups(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(otherGroup, alicePhone, "M1", "/zap hello"))
	b.HandleMessage(context.Background(), textMsg(alicePhone, alicePhone, "M2", "/zap in a DM"))
	b.Wait()
	if stored(t, b, otherGroup) != 0 || stored(t, b, alicePhone) != 0 {
		t.Fatal("messages outside allowed groups must not be stored")
	}
	if len(nt.sent) != 0 || len(wa.reactions) != 0 {
		t.Fatal("messages outside allowed groups must not trigger")
	}
}

func TestStoresAllowedGroupWithoutTrigger(t *testing.T) {
	b, _, nt := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "good morning"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "M2", "no prefix here"))
	b.Wait()
	if n := stored(t, b, allowedGroup); n != 2 {
		t.Fatalf("want 2 stored, got %d", n)
	}
	if len(nt.sent) != 0 {
		t.Fatal("plain messages must not trigger")
	}
}

func TestTriggers(t *testing.T) {
	quoteBot := &waE2E.ContextInfo{StanzaID: proto.String("BOTMSG"), Participant: proto.String(botPhone.String())}
	quoteBotLID := &waE2E.ContextInfo{StanzaID: proto.String("BOTMSG"), Participant: proto.String(botLID.String())}
	quoteBob := &waE2E.ContextInfo{StanzaID: proto.String("BOBMSG"), Participant: proto.String(bobPhone.String())}
	mentionBot := &waE2E.ContextInfo{MentionedJID: []string{botPhone.String()}}
	mentionBotLID := &waE2E.ContextInfo{MentionedJID: []string{botLID.String()}}
	mentionBob := &waE2E.ContextInfo{MentionedJID: []string{bobPhone.String()}}

	lidAlice := textMsg(allowedGroup, aliceLID, "X", "/zap via lid")
	lidAlice.Info.AddressingMode = types.AddressingModeLID
	lidAlice.Info.SenderAlt = alicePhone

	fromMe := textMsg(allowedGroup, botPhone, "X", "/zap talking to myself")
	fromMe.Info.IsFromMe = true

	cases := []struct {
		name string
		evt  *events.Message
		want bool
	}{
		{"prefix", textMsg(allowedGroup, alicePhone, "X", "/zap what is for dinner?"), true},
		{"prefix upper case with leading spaces", textMsg(allowedGroup, alicePhone, "X", "   /ZAP hi"), true},
		{"prefix inside a word", textMsg(allowedGroup, alicePhone, "X", "/zapper"), false},
		{"mention by phone JID", extMsg(allowedGroup, alicePhone, "X", "@bot hi", mentionBot), true},
		{"mention by LID", extMsg(allowedGroup, alicePhone, "X", "@bot hi", mentionBotLID), true},
		{"mention of someone else", extMsg(allowedGroup, alicePhone, "X", "@bob hi", mentionBob), false},
		{"reply to the bot", extMsg(allowedGroup, alicePhone, "X", "and tomorrow?", quoteBot), true},
		{"reply to the bot by LID", extMsg(allowedGroup, alicePhone, "X", "and tomorrow?", quoteBotLID), true},
		{"reply to someone else", extMsg(allowedGroup, alicePhone, "X", "agreed", quoteBob), false},
		{"allowed sender via SenderAlt", lidAlice, true},
		{"not allowed sender with prefix", textMsg(allowedGroup, bobPhone, "X", "/zap hi"), false},
		{"not allowed sender mentioning the bot", extMsg(allowedGroup, bobPhone, "X", "@bot hi", mentionBot), false},
		{"not allowed sender replying to the bot", extMsg(allowedGroup, bobPhone, "X", "thanks", quoteBot), false},
		{"own message", fromMe, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, wa, nt := newTestBridge(t)
			b.HandleMessage(context.Background(), c.evt)
			b.Wait()
			if stored(t, b, allowedGroup) != 1 {
				t.Fatal("message from an allowed group must be stored")
			}
			if got := len(nt.sent) == 1; got != c.want {
				t.Fatalf("triggered=%v, want %v", got, c.want)
			}
			if !c.want {
				if len(wa.reactions) != 0 {
					t.Fatal("no reaction expected")
				}
				return
			}
			if len(wa.reactions) != 1 || wa.reactions[0].emoji != PendingReaction || wa.reactions[0].id != "X" {
				t.Fatalf("want one pending reaction on X, got %+v", wa.reactions)
			}
			p := nt.sent[0]
			if p.Chat != allowedGroup.String() || p.ChatKind != ChatKindGroup || p.ChatName != "Family" || p.ID != "X" ||
				p.Text == "" || p.SenderName != "Alice" || p.Timestamp.IsZero() {
				t.Fatalf("unexpected payload %+v", p)
			}
		})
	}
}

func TestTriggerQuotedFromStore(t *testing.T) {
	b, _, nt := newTestBridge(t)
	bobMsg := textMsg(allowedGroup, bobPhone, "Q1", "the clinic is Vida Vet")
	bobMsg.Info.PushName = "Bob"
	b.HandleMessage(context.Background(), bobMsg)
	quote := &waE2E.ContextInfo{StanzaID: proto.String("Q1"), Participant: proto.String(bobPhone.String())}
	b.HandleMessage(context.Background(), extMsg(allowedGroup, alicePhone, "T1", "/zap book this clinic", quote))
	b.Wait()

	if len(nt.sent) != 1 || nt.sent[0].Quoted == nil {
		t.Fatalf("want one trigger with quoted, got %+v", nt.sent)
	}
	q := nt.sent[0].Quoted
	if q.ID != "Q1" || q.Sender != bobPhone.String() || q.SenderName != "Bob" ||
		q.Text != "the clinic is Vida Vet" || q.Kind != KindText || q.Timestamp.IsZero() {
		t.Fatalf("unexpected quoted %+v", q)
	}
	if q.Media != nil {
		t.Fatalf("text quote must carry no media, got %+v", q.Media)
	}
}

func TestTriggerQuotedWithMedia(t *testing.T) {
	b, _, nt := newTestBridge(t)
	ctx := context.Background()
	if err := b.Store.Save(ctx, store.Message{
		Chat: allowedGroup.String(), ID: "IMG1", Sender: bobPhone.String(), SenderName: "Bob",
		Timestamp: time.Unix(1_700_000_000, 0), Text: "flyer", Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.AddMedia(ctx, store.Media{
		Chat: allowedGroup.String(), ID: "IMG1", Kind: KindImage, Mime: "image/jpeg",
		Timestamp: time.Unix(1_700_000_000, 0), Path: "/media/IMG1.jpg",
		Status: store.MediaDownloaded, Description: "a flyer of the Vida Vet clinic",
	}); err != nil {
		t.Fatal(err)
	}
	quote := &waE2E.ContextInfo{StanzaID: proto.String("IMG1"), Participant: proto.String(bobPhone.String())}
	b.HandleMessage(ctx, extMsg(allowedGroup, alicePhone, "T1", "/zap what clinic is this?", quote))
	b.Wait()

	if len(nt.sent) != 1 || nt.sent[0].Quoted == nil || nt.sent[0].Quoted.Media == nil {
		t.Fatalf("want one trigger with quoted media, got %+v", nt.sent)
	}
	m := nt.sent[0].Quoted.Media
	if m.Type != KindImage || m.Mime != "image/jpeg" || m.Path != "/media/IMG1.jpg" ||
		m.Status != store.MediaDownloaded || m.Description != "a flyer of the Vida Vet clinic" {
		t.Fatalf("unexpected quoted media %+v", m)
	}
}

func TestTriggerQuotedNotStoredFallsBackToContextInfo(t *testing.T) {
	b, _, nt := newTestBridge(t)
	quote := &waE2E.ContextInfo{
		StanzaID:    proto.String("OLD1"),
		Participant: proto.String(bobPhone.String()),
		QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: proto.String("Vida Vet flyer"),
		}},
	}
	b.HandleMessage(context.Background(), extMsg(allowedGroup, alicePhone, "T1", "/zap what is this?", quote))
	b.Wait()

	if len(nt.sent) != 1 || nt.sent[0].Quoted == nil {
		t.Fatalf("want one trigger with quoted, got %+v", nt.sent)
	}
	q := nt.sent[0].Quoted
	if q.ID != "OLD1" || q.Sender != bobPhone.String() || q.SenderName != "" ||
		q.Text != "Vida Vet flyer" || q.Kind != KindImage || !q.Timestamp.IsZero() || q.Media != nil {
		t.Fatalf("unexpected quoted %+v", q)
	}
}

func TestTriggerWithoutQuoteOmitsQuoted(t *testing.T) {
	b, _, nt := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "T1", "/zap hello"))
	b.Wait()

	if len(nt.sent) != 1 || nt.sent[0].Quoted != nil {
		t.Fatalf("want one trigger without quoted, got %+v", nt.sent)
	}
	body, err := json.Marshal(nt.sent[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"quoted"`) {
		t.Fatalf("payload JSON must omit quoted, got %s", body)
	}
}

func doJSON(t *testing.T, h http.Handler, method, target, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestSendRefusesChatNotAllowed(t *testing.T) {
	b, wa, _ := newTestBridge(t)
	for _, chat := range []string{otherGroup.String(), alicePhone.String()} {
		rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+chat+`","text":"hi"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: want 403, got %d", chat, rec.Code)
		}
	}
	if len(wa.sent) != 0 {
		t.Fatal("nothing may be sent to a chat outside the allowlist")
	}
}

func TestSendDMTargets(t *testing.T) {
	b, wa, _ := newTestBridge(t)
	var logs bytes.Buffer
	b.Log = slog.New(slog.NewTextHandler(&logs, nil))
	// Alice is listed by phone JID only; Bob is not listed at all.
	b.DMTargets, _ = ParseJIDSet([]string{alicePhone.String()})
	send := func(chat, extra string) int {
		rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+chat+`","text":"secret reminder"`+extra+`}`)
		return rec.Code
	}

	if code := send(alicePhone.String(), ""); code != http.StatusOK {
		t.Fatalf("listed phone JID: want 200, got %d", code)
	}
	if code := send("5511911111111:3@s.whatsapp.net", ""); code != http.StatusOK {
		t.Fatalf("device JID of a listed target: want 200, got %d", code)
	}
	// Her LID is only accepted once the LID store links it to the listed phone JID.
	if code := send(aliceLID.String(), ""); code != http.StatusForbidden {
		t.Fatalf("unlinked LID: want 403, got %d", code)
	}
	wa.alts = map[types.JID]types.JID{aliceLID: alicePhone, alicePhone: aliceLID}
	if code := send(aliceLID.String(), ""); code != http.StatusOK {
		t.Fatalf("LID of a listed phone JID: want 200, got %d", code)
	}
	for _, chat := range []string{bobPhone.String(), otherGroup.String(), "status@broadcast"} {
		if code := send(chat, ""); code != http.StatusForbidden {
			t.Fatalf("%s: want 403, got %d", chat, code)
		}
	}
	if code := send(alicePhone.String(), `,"quote_id":"Q1"`); code != http.StatusNotFound {
		t.Fatalf("unknown quote_id in a DM: want 404, got %d", code)
	}

	want := []types.JID{alicePhone, alicePhone, aliceLID}
	if len(wa.sent) != len(want) {
		t.Fatalf("want %d sends, got %+v", len(want), wa.sent)
	}
	for i, s := range wa.sent {
		if s.chat != want[i] || s.quote != nil || s.text != "secret reminder" {
			t.Fatalf("send %d: unexpected %+v", i, s)
		}
	}
	// Every send is stored under the one canonical chat, the phone JID.
	if n, lid := stored(t, b, alicePhone), stored(t, b, aliceLID); n != 3 || lid != 0 {
		t.Fatalf("want the 3 sends stored under the phone JID, got %d (and %d under the LID)", n, lid)
	}
	out := logs.String()
	if strings.Contains(out, "secret reminder") || strings.Contains(out, alicePhone.User) || strings.Contains(out, bobPhone.User) {
		t.Fatalf("logs must not hold the text or a full number:\n%s", out)
	}
	if !strings.Contains(out, "sent dm") || !strings.Contains(out, "…1111@s.whatsapp.net") {
		t.Fatalf("each DM send must be logged with a redacted target:\n%s", out)
	}
}

func TestSendDMTargetByLID(t *testing.T) {
	b, wa, _ := newTestBridge(t)
	b.DMTargets, _ = ParseJIDSet([]string{aliceLID.String()})
	wa.alts = map[types.JID]types.JID{alicePhone: aliceLID, aliceLID: alicePhone}
	for _, chat := range []types.JID{aliceLID, alicePhone} {
		if rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+chat.String()+`","text":"hi"}`); rec.Code != http.StatusOK {
			t.Fatalf("%s: want 200, got %d", chat, rec.Code)
		}
	}
	if rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+bobPhone.String()+`","text":"hi"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted DM: want 403, got %d", rec.Code)
	}
}

func TestSendBadRequests(t *testing.T) {
	b, wa, _ := newTestBridge(t)
	for _, body := range []string{
		`not json`,
		`{"text":"no chat"}`,
		`{"chat":"` + allowedGroup.String() + `","text":"   "}`,
		`{"chat":"` + allowedGroup.String() + `","text":"hi","extra":1}`,
	} {
		if rec, _ := doJSON(t, b.Handler(), "POST", "/send", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d", body, rec.Code)
		}
	}
	rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+allowedGroup.String()+`","text":"hi","quote_id":"MISSING"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown quote_id: want 404, got %d", rec.Code)
	}
	if len(wa.sent) != 0 {
		t.Fatal("bad requests must not send")
	}
}

func TestSendQuotesAndClearsReaction(t *testing.T) {
	b, wa, _ := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, alicePhone, "Q1", "/zap question"))
	b.Wait()

	rec, out := doJSON(t, b.Handler(), "POST", "/send",
		`{"chat":"`+allowedGroup.String()+`","text":"answer","quote_id":"Q1"}`)
	if rec.Code != http.StatusOK || out["id"] != "SENT1" {
		t.Fatalf("want 200 with id, got %d %v", rec.Code, out)
	}
	if len(wa.sent) != 1 || wa.sent[0].quote == nil || wa.sent[0].quote.ID != "Q1" || wa.sent[0].text != "answer" {
		t.Fatalf("unexpected send %+v", wa.sent)
	}
	last := wa.reactions[len(wa.reactions)-1]
	if last.emoji != "" || last.id != "Q1" || last.sender != alicePhone {
		t.Fatalf("pending reaction must be cleared on Q1, got %+v", last)
	}
	if n := stored(t, b, allowedGroup); n != 2 {
		t.Fatalf("sent message must be stored too, got %d messages", n)
	}
}

func TestMessagesAndHealth(t *testing.T) {
	b, _, _ := newTestBridge(t)
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M1", "one"))
	b.HandleMessage(context.Background(), textMsg(allowedGroup, bobPhone, "M2", "two"))

	rec, out := doJSON(t, b.Handler(), "GET", "/messages?chat="+allowedGroup.String()+"&limit=1", "")
	msgs, _ := out["messages"].([]any)
	if rec.Code != http.StatusOK || len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d %v", rec.Code, out)
	}
	if rec, _ := doJSON(t, b.Handler(), "GET", "/messages?chat="+otherGroup.String(), ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other chat: want 403, got %d", rec.Code)
	}
	if rec, _ := doJSON(t, b.Handler(), "GET", "/messages?since=yesterday", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad since: want 400, got %d", rec.Code)
	}
	if rec, _ := doJSON(t, b.Handler(), "POST", "/messages", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /messages: want 405, got %d", rec.Code)
	}
	// Rows of a group that is no longer allowed are not served.
	if err := b.Store.Save(context.Background(), store.Message{Chat: otherGroup.String(), ID: "OLD", Sender: "x", Timestamp: time.Now(), Kind: KindText}); err != nil {
		t.Fatal(err)
	}
	rec, out = doJSON(t, b.Handler(), "GET", "/messages", "")
	msgs, _ = out["messages"].([]any)
	if rec.Code != http.StatusOK || len(msgs) != 2 {
		t.Fatalf("all chats: want the 2 allowed messages, got %d %v", rec.Code, out)
	}
	rec, out = doJSON(t, b.Handler(), "GET", "/healthz", "")
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("healthz: %d %v", rec.Code, out)
	}
}

func TestReplyTriggerOff(t *testing.T) {
	quoteBot := &waE2E.ContextInfo{StanzaID: proto.String("BOTMSG"), Participant: proto.String(botPhone.String())}
	replyMention := &waE2E.ContextInfo{
		StanzaID: proto.String("BOTMSG"), Participant: proto.String(botPhone.String()),
		MentionedJID: []string{botPhone.String()},
	}
	cases := []struct {
		name string
		evt  *events.Message
		want bool
	}{
		{"plain reply to the bot", extMsg(allowedGroup, alicePhone, "X", "thanks!", quoteBot), false},
		{"reply to the bot with the prefix", extMsg(allowedGroup, alicePhone, "X", "/zap and tomorrow?", quoteBot), true},
		{"reply to the bot mentioning it", extMsg(allowedGroup, alicePhone, "X", "@bot and tomorrow?", replyMention), true},
		{"prefix", textMsg(allowedGroup, alicePhone, "X", "/zap hi"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _, nt := newTestBridge(t)
			b.NoReplyTrigger = true
			b.HandleMessage(context.Background(), c.evt)
			b.Wait()
			if got := len(nt.sent) == 1; got != c.want {
				t.Fatalf("triggered=%v, want %v", got, c.want)
			}
		})
	}
}
