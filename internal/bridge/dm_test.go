package bridge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// newDMBridge is newTestBridge with Alice's private chat in dm_targets (by phone JID)
// and the LID store linking her LID to it.
func newDMBridge(t *testing.T) (*Bridge, *fakeWA, *fakeNotifier) {
	t.Helper()
	b, wa, nt := newTestBridge(t)
	b.DMTargets, _ = ParseJIDSet([]string{alicePhone.String()})
	wa.alts = map[types.JID]types.JID{aliceLID: alicePhone, alicePhone: aliceLID}
	return b, wa, nt
}

// dmMsg is a direct message in Alice's chat: from her, or from the bot when fromMe.
func dmMsg(chat types.JID, id, text string, fromMe bool) *events.Message {
	evt := textMsg(chat, chat, id, text)
	if fromMe {
		evt.Info.Sender, evt.Info.IsFromMe = botPhone, true
	}
	return evt
}

func TestUnlistedDMIgnoredAndNotStored(t *testing.T) {
	b, wa, nt := newDMBridge(t)
	b.HandleMessage(context.Background(), dmMsg(bobPhone, "M1", "/zap hello", false))
	b.HandleMessage(context.Background(), dmMsg(bobPhone, "M2", "/zap from me", true))
	b.Wait()
	if stored(t, b, bobPhone) != 0 {
		t.Fatal("a DM outside dm_targets must not be stored")
	}
	if len(nt.sent) != 0 || len(wa.reactions) != 0 || len(wa.sent) != 0 {
		t.Fatal("a DM outside dm_targets must not trigger")
	}
}

func TestListedDMStoredBothDirections(t *testing.T) {
	b, _, nt := newDMBridge(t)
	b.HandleMessage(context.Background(), dmMsg(alicePhone, "M1", "remind me to buy bread", false))
	b.HandleMessage(context.Background(), dmMsg(alicePhone, "M2", "sent from my phone", true))
	b.Wait()
	if n := stored(t, b, alicePhone); n != 2 {
		t.Fatalf("want both directions stored, got %d", n)
	}
	if len(nt.sent) != 0 {
		t.Fatal("plain text in a DM must not trigger")
	}
}

func TestDMTriggers(t *testing.T) {
	quoteBot := &waE2E.ContextInfo{StanzaID: proto.String("BOTMSG"), Participant: proto.String(botPhone.String())}
	mentionBot := &waE2E.ContextInfo{MentionedJID: []string{botPhone.String()}}
	cases := []struct {
		name string
		evt  *events.Message
		want bool
	}{
		{"prefix", dmMsg(alicePhone, "X", "/zap remind me at 6", false), true},
		{"prefix by LID", dmMsg(aliceLID, "X", "/ZAP remind me at 6", false), true},
		{"plain text", dmMsg(alicePhone, "X", "remind me at 6", false), false},
		{"reply to the bot", extMsg(alicePhone, alicePhone, "X", "and tomorrow?", quoteBot), false},
		{"mention of the bot", extMsg(alicePhone, alicePhone, "X", "@bot hi", mentionBot), false},
		{"own message with prefix", dmMsg(alicePhone, "X", "/zap from me", true), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, wa, nt := newDMBridge(t)
			b.HandleMessage(context.Background(), c.evt)
			b.Wait()
			if stored(t, b, alicePhone) != 1 {
				t.Fatal("a listed DM must be stored under the phone JID")
			}
			if got := len(nt.sent) == 1; got != c.want {
				t.Fatalf("triggered=%v, want %v", got, c.want)
			}
			if !c.want {
				return
			}
			p := nt.sent[0]
			if p.Chat != alicePhone.String() || p.ChatKind != ChatKindDM || p.ChatName != "Alice" ||
				p.ID != "X" || p.SenderRole != RoleTrusted || p.QuotaUsed != 0 {
				t.Fatalf("unexpected payload %+v", p)
			}
			if len(wa.reactions) != 1 || wa.reactions[0].emoji != PendingReaction || wa.reactions[0].chat != c.evt.Info.Chat {
				t.Fatalf("want one pending reaction in the DM, got %+v", wa.reactions)
			}
		})
	}
}

func TestDMOwnerRoleAndSenderCheck(t *testing.T) {
	b, _, nt := newDMBridge(t)
	b.SenderPolicy, b.MonthlyQuota = SenderModeMembers, 1
	b.Policy.Owner, _ = ParseJIDSet([]string{alicePhone.String()})
	for _, id := range []string{"T1", "T2"} {
		b.HandleMessage(context.Background(), dmMsg(alicePhone, id, "/zap hi", false))
	}
	b.Wait()
	if len(nt.sent) != 2 || nt.sent[0].SenderRole != RoleOwner || nt.sent[1].QuotaUsed != 0 {
		t.Fatalf("the owner has no quota in a DM either, got %+v", nt.sent)
	}

	// Under the allowlist sender policy, a listed DM from a sender off the allowlist
	// is stored but cannot call the bot.
	b, _, nt = newTestBridge(t)
	b.DMTargets, _ = ParseJIDSet([]string{bobPhone.String()})
	b.HandleMessage(context.Background(), dmMsg(bobPhone, "T1", "/zap hi", false))
	b.Wait()
	if stored(t, b, bobPhone) != 1 || len(nt.sent) != 0 {
		t.Fatalf("want stored and not triggered, got %d stored and %+v", stored(t, b, bobPhone), nt.sent)
	}
}

func TestDMLIDAndPhoneShareOneChat(t *testing.T) {
	b, _, _ := newTestBridge(t)
	// Listed by LID; messages arrive under both forms and through SenderAlt.
	b.DMTargets, _ = ParseJIDSet([]string{aliceLID.String()})
	b.HandleMessage(context.Background(), dmMsg(aliceLID, "M1", "by lid, no store entry yet", false))
	b.Wait()
	if stored(t, b, aliceLID) != 1 {
		t.Fatal("with no phone JID known, the LID is the chat id")
	}

	b, wa, nt := newTestBridge(t)
	b.DMTargets, _ = ParseJIDSet([]string{aliceLID.String()})
	viaAlt := dmMsg(aliceLID, "M1", "/zap via SenderAlt", false)
	viaAlt.Info.SenderAlt = alicePhone
	b.HandleMessage(context.Background(), viaAlt)
	wa.alts = map[types.JID]types.JID{aliceLID: alicePhone, alicePhone: aliceLID}
	b.HandleMessage(context.Background(), dmMsg(alicePhone, "M2", "by phone", false))
	b.HandleMessage(context.Background(), dmMsg(aliceLID, "M3", "by lid", false))
	fromMe := dmMsg(aliceLID, "M4", "own message", true)
	fromMe.Info.RecipientAlt = alicePhone
	b.HandleMessage(context.Background(), fromMe)
	rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+aliceLID.String()+`","text":"reminder"}`)
	b.Wait()
	if rec.Code != http.StatusOK {
		t.Fatalf("send: want 200, got %d", rec.Code)
	}
	if n, lid := stored(t, b, alicePhone), stored(t, b, aliceLID); n != 5 || lid != 0 {
		t.Fatalf("want 5 messages under the phone JID and none under the LID, got %d and %d", n, lid)
	}
	if len(nt.sent) != 1 || nt.sent[0].Chat != alicePhone.String() {
		t.Fatalf("the trigger must name the phone JID chat, got %+v", nt.sent)
	}
	// GET /messages answers by either form with the same conversation.
	for _, chat := range []types.JID{alicePhone, aliceLID} {
		rec, out := doJSON(t, b.Handler(), "GET", "/messages?chat="+chat.String(), "")
		if msgs, _ := out["messages"].([]any); rec.Code != http.StatusOK || len(msgs) != 5 {
			t.Fatalf("GET /messages?chat=%s: want 5, got %d %v", chat, rec.Code, out)
		}
	}
}

func TestDMQuoteAndClearReaction(t *testing.T) {
	b, wa, _ := newDMBridge(t)
	b.HandleMessage(context.Background(), dmMsg(aliceLID, "Q1", "/zap remind me at 6", false))
	b.Wait()
	rec, out := doJSON(t, b.Handler(), "POST", "/send",
		`{"chat":"`+alicePhone.String()+`","text":"noted","quote_id":"Q1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %v", rec.Code, out)
	}
	if len(wa.sent) != 1 || wa.sent[0].quote == nil || wa.sent[0].quote.ID != "Q1" || wa.sent[0].chat != alicePhone {
		t.Fatalf("want a quoted send to the DM, got %+v", wa.sent)
	}
	last := wa.reactions[len(wa.reactions)-1]
	if last.emoji != "" || last.id != "Q1" {
		t.Fatalf("pending reaction must be cleared on Q1, got %+v", last)
	}
	m, err := b.Store.Get(context.Background(), alicePhone.String(), out["id"].(string))
	if err != nil || m.QuotedID != "Q1" || m.Text != "noted" {
		t.Fatalf("the reply must be stored in the DM, got %+v %v", m, err)
	}
	// A group cannot quote a DM message.
	rec, _ = doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+allowedGroup.String()+`","text":"x","quote_id":"Q1"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("quoting a DM message in a group: want 404, got %d", rec.Code)
	}
}

func TestDMHistoryPrivate(t *testing.T) {
	b, _, nt := newDMBridge(t)
	ctx := context.Background()
	b.HandleMessage(ctx, dmMsg(alicePhone, "D1", "my secret plan", false))
	b.HandleMessage(ctx, textMsg(allowedGroup, bobPhone, "G1", "hello group"))
	// A group trigger quoting the DM message's id gets nothing from the DM.
	quote := &waE2E.ContextInfo{StanzaID: proto.String("D1"), Participant: proto.String(alicePhone.String())}
	b.HandleMessage(ctx, extMsg(allowedGroup, alicePhone, "T1", "/zap what was it?", quote))
	b.Wait()

	rec, out := doJSON(t, b.Handler(), "GET", "/messages", "")
	msgs, _ := out["messages"].([]any)
	if rec.Code != http.StatusOK || len(msgs) != 2 {
		t.Fatalf("GET /messages without chat= must list only the group, got %d %v", rec.Code, out)
	}
	for _, m := range msgs {
		if m.(map[string]any)["chat"] != allowedGroup.String() {
			t.Fatalf("DM row leaked into an unscoped listing: %v", m)
		}
	}
	if len(nt.sent) != 1 || nt.sent[0].Quoted == nil || nt.sent[0].Quoted.Text != "" {
		t.Fatalf("a group trigger must not carry DM text, got %+v", nt.sent)
	}
	// Once Alice is off dm_targets, her history is not served at all.
	b.DMTargets = JIDSet{}
	if rec, _ := doJSON(t, b.Handler(), "GET", "/messages?chat="+alicePhone.String(), ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted DM history: want 403, got %d", rec.Code)
	}
	// DM media is not downloaded, so GET /media has nothing of the DM either.
	if _, err := b.Store.GetMedia(ctx, alicePhone.String(), "D1"); !errors.Is(err, store.ErrMediaNotFound) {
		t.Fatalf("no media item may exist for a DM, got %v", err)
	}
}

func TestDMLogsRedacted(t *testing.T) {
	b, _, _ := newDMBridge(t)
	var logs bytes.Buffer
	b.Log = slog.New(slog.NewTextHandler(&logs, nil))
	b.HandleMessage(context.Background(), dmMsg(alicePhone, "T1", "/zap my secret errand", false))
	b.Wait()
	out := logs.String()
	if !strings.Contains(out, "trigger") || !strings.Contains(out, "…1111@s.whatsapp.net") {
		t.Fatalf("the DM trigger must be logged with a redacted chat:\n%s", out)
	}
	if strings.Contains(out, "secret errand") || strings.Contains(out, alicePhone.User) {
		t.Fatalf("logs must not hold the text or a full number:\n%s", out)
	}
}
