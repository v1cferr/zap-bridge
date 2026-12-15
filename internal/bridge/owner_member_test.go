package bridge

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// newOwnerMemberBridge is newOwnerBridge with owner_member_groups on: plainGroup,
// where the owner is a plain member, is an owner-member group.
func newOwnerMemberBridge(t *testing.T) (*Bridge, *fakeWA, *fakeNotifier, *clock) {
	t.Helper()
	b, wa, nt, clk := newOwnerBridge(t)
	b.Policy.OwnerMemberGroups = true
	b.OwnerOnlyRefusalText = "Aqui só o Victor pode me chamar."
	return b, wa, nt, clk
}

func TestClassifyOwnerMember(t *testing.T) {
	p := &Policy{Mode: ModeOwnerAdmin, Owner: mustSet(ownerPhone, ownerLID), Allow: mustSet(allowedGroup), OwnerMemberGroups: true}
	owner := p.ExpandOwner(context.Background(), &fakeWA{})
	cases := []struct {
		name    string
		chat    types.JID
		members []types.GroupParticipant
		want    GroupStatus
	}{
		{"owner member", plainGroup, []types.GroupParticipant{admin(bobPhone), member(ownerPhone)}, StatusOwnerMember},
		{"owner member by LID", plainGroup, []types.GroupParticipant{member(ownerLID)}, StatusOwnerMember},
		{"owner admin stays owner admin", ownerGroup, []types.GroupParticipant{admin(ownerPhone)}, StatusOwnerAdmin},
		{"owner absent stays refused", plainGroup, []types.GroupParticipant{admin(bobPhone)}, StatusOwnerAbsent},
		{"allowed_groups stays fully active", allowedGroup, []types.GroupParticipant{member(ownerPhone)}, StatusAllowlist},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := p.Classify(c.chat, c.members, owner); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	if s := StatusOwnerMember; s.Active() || !s.Served() || !s.OwnerOnly() || s.Refusable() || s.Access() != AccessOwnerMember {
		t.Fatalf("StatusOwnerMember: active=%v served=%v ownerOnly=%v refusable=%v access=%q",
			s.Active(), s.Served(), s.OwnerOnly(), s.Refusable(), s.Access())
	}
	allowlist := &Policy{Mode: ModeAllowlist, Owner: mustSet(ownerPhone), OwnerMemberGroups: true}
	if got := allowlist.Classify(plainGroup, []types.GroupParticipant{member(ownerPhone)}, owner); got != StatusNotAllowed {
		t.Fatalf("allowlist mode ignores owner_member_groups, got %q", got)
	}
}

func TestOwnerMemberGroupOwnerTriggers(t *testing.T) {
	b, wa, nt, _ := newOwnerMemberBridge(t)
	ctx := context.Background()
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "M1", "context for the call"))
	b.HandleMessage(ctx, textMsg(plainGroup, ownerPhone, "M2", "/zap summarize"))
	// The owner, LID-addressed, calling by mention.
	mention := extMsg(plainGroup, ownerLID, "M3", "@bot and now?", &waE2E.ContextInfo{MentionedJID: []string{botLID.String()}})
	b.HandleMessage(ctx, mention)
	b.Wait()

	if n := stored(t, b, plainGroup); n != 3 {
		t.Fatalf("every message of an owner-member group is stored, got %d", n)
	}
	if len(nt.sent) != 2 || len(wa.reactions) != 2 || len(wa.sent) != 0 {
		t.Fatalf("the owner's calls trigger: %d webhooks, %d reactions, %+v sent", len(nt.sent), len(wa.reactions), wa.sent)
	}
	for _, p := range nt.sent {
		if p.GroupAccess != AccessOwnerMember || p.SenderRole != RoleOwner || p.ChatKind != ChatKindGroup || p.Chat != plainGroup.String() {
			t.Fatalf("payload: %+v", p)
		}
	}

	// An owner-admin group says so too.
	b.HandleMessage(ctx, textMsg(ownerGroup, alicePhone, "M4", "/zap hi"))
	b.Wait()
	if last := nt.sent[len(nt.sent)-1]; last.GroupAccess != AccessOwnerAdmin {
		t.Fatalf("owner-admin group: group_access %q", last.GroupAccess)
	}
}

func TestOwnerMemberGroupRefusesEveryoneElse(t *testing.T) {
	b, wa, nt, _ := newOwnerMemberBridge(t)
	ctx := context.Background()
	// Alice is a trusted sender (allowed_senders) and Bob a plain member; neither may
	// call the bot here, under either sender policy.
	b.SenderPolicy, b.MonthlyQuota = SenderModeMembers, 5
	b.HandleMessage(ctx, textMsg(plainGroup, alicePhone, "M1", "/zap hi"))
	b.HandleMessage(ctx, extMsg(plainGroup, bobPhone, "M2", "@bot hi", &waE2E.ContextInfo{MentionedJID: []string{botPhone.String()}}))
	b.Wait()

	if len(nt.sent) != 0 || len(wa.reactions) != 0 {
		t.Fatalf("a call by someone else must not react nor call the webhook: %d webhooks, %+v", len(nt.sent), wa.reactions)
	}
	if len(wa.sent) != 1 || wa.sent[0].text != b.OwnerOnlyRefusalText || wa.sent[0].quote == nil || wa.sent[0].quote.ID != "M1" {
		t.Fatalf("want one quoted owner-only refusal per hour, got %+v", wa.sent)
	}
	if n := stored(t, b, plainGroup); n != 2 {
		t.Fatalf("the refused calls are still stored as group context, got %d", n)
	}
	usage, err := b.Store.ListQuota(ctx, QuotaMonth(b.Policy.now()))
	if err != nil || len(usage) != 0 {
		t.Fatalf("a refused call uses no quota: %+v %v", usage, err)
	}
}

func TestOwnerMemberGroupHTTP(t *testing.T) {
	b, wa, _, _ := newOwnerMemberBridge(t)
	withMedia(t, b)
	ctx := context.Background()
	h := b.Handler()
	b.HandleMessage(ctx, textMsg(ownerGroup, bobPhone, "A1", "active group"))
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "P1", "owner-member group"))
	b.HandleMessage(ctx, mediaEvt(ownerGroup, bobPhone, "AIMG", imageMessage("a", 8)))
	b.HandleMessage(ctx, mediaEvt(plainGroup, bobPhone, "PIMG", imageMessage("p", 8)))
	b.Wait()

	// POST /send may answer the owner there.
	rec, _ := doJSON(t, h, "POST", "/send", `{"chat":"`+plainGroup.String()+`","text":"answer","quote_id":"P1"}`)
	if rec.Code != http.StatusOK || len(wa.sent) != 1 || wa.sent[0].chat != plainGroup {
		t.Fatalf("/send to an owner-member group: %d %+v", rec.Code, wa.sent)
	}

	chatsOf := func(key, target string) map[string]int {
		t.Helper()
		rec, out := doJSON(t, h, "GET", target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %v", target, rec.Code, out)
		}
		got := map[string]int{}
		for _, raw := range out[key].([]any) {
			got[raw.(map[string]any)["chat"].(string)]++
		}
		return got
	}
	if got := chatsOf("messages", "/messages"); got[plainGroup.String()] != 0 || got[ownerGroup.String()] != 2 {
		t.Fatalf("unscoped /messages must leave the owner-member group out: %v", got)
	}
	if got := chatsOf("messages", "/messages?chat="+plainGroup.String()); got[plainGroup.String()] != 3 || len(got) != 1 {
		t.Fatalf("/messages?chat= serves it: %v", got)
	}
	if got := chatsOf("media", "/media"); got[plainGroup.String()] != 0 || got[ownerGroup.String()] != 1 {
		t.Fatalf("unscoped /media must leave the owner-member group out: %v", got)
	}
	if got := chatsOf("media", "/media?chat="+plainGroup.String()); got[plainGroup.String()] != 1 || len(got) != 1 {
		t.Fatalf("/media?chat= serves it: %v", got)
	}
	if rec := getRaw(t, h, "/media/file?chat="+plainGroup.String()+"&id=PIMG"); rec.Code != http.StatusOK {
		t.Fatalf("/media/file of an owner-member group: %d", rec.Code)
	}

	// The owner leaves: nothing more is stored, and the old rows stay out of reach.
	wa.members[plainGroup] = []types.GroupParticipant{admin(bobPhone), member(alicePhone)}
	b.HandleEvent(&events.GroupInfo{JID: plainGroup, Leave: []types.JID{ownerPhone}})
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "P2", "after the owner left"))
	b.Wait()
	if n := stored(t, b, plainGroup); n != 3 { // P1, PIMG, the sent answer; not P2
		t.Fatalf("after the owner left: %d stored", n)
	}
	for _, target := range []string{"/messages?chat=" + plainGroup.String(), "/media?chat=" + plainGroup.String()} {
		if rec, _ := doJSON(t, h, "GET", target, ""); rec.Code != http.StatusForbidden {
			t.Fatalf("%s after the owner left: want 403, got %d", target, rec.Code)
		}
	}
	if got := chatsOf("messages", "/messages"); got[plainGroup.String()] != 0 {
		t.Fatalf("old rows stay scoped: %v", got)
	}
}

func TestOwnerOnlyRefusalText(t *testing.T) {
	b, wa, _, clk := newOwnerMemberBridge(t)
	ctx := context.Background()
	// A group where the owner is absent keeps the plain refusal.
	wa.members[otherGroup] = []types.GroupParticipant{admin(bobPhone)}
	b.HandleMessage(ctx, textMsg(otherGroup, alicePhone, "O1", "/zap hi"))
	b.HandleMessage(ctx, textMsg(plainGroup, alicePhone, "P1", "/zap hi"))
	b.Wait()
	if len(wa.sent) != 2 {
		t.Fatalf("want one refusal per group, got %+v", wa.sent)
	}
	for _, s := range wa.sent {
		want := b.RefusalText
		if s.chat == plainGroup {
			want = b.OwnerOnlyRefusalText
		}
		if s.text != want {
			t.Fatalf("refusal in %s: got %q, want %q", s.chat, s.text, want)
		}
	}

	// Empty falls back to refusal_text, with the same hourly limit.
	b.OwnerOnlyRefusalText = ""
	clk.Add(RefusalInterval + time.Second)
	b.HandleMessage(ctx, textMsg(plainGroup, alicePhone, "P2", "/zap again"))
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "P3", "/zap again"))
	b.Wait()
	if len(wa.sent) != 3 || wa.sent[2].text != b.RefusalText || wa.sent[2].quote.ID != "P2" {
		t.Fatalf("empty owner-only text falls back to refusal_text once an hour: %+v", wa.sent)
	}
}

func TestOwnerMemberPromotionAndDemotion(t *testing.T) {
	b, wa, nt, _ := newOwnerMemberBridge(t)
	ctx := context.Background()
	if s := b.Policy.Status(ctx, plainGroup); s != StatusOwnerMember {
		t.Fatalf("got %q", s)
	}
	// Promoted: the group becomes fully active, and a trusted sender may call.
	wa.members[plainGroup] = []types.GroupParticipant{admin(ownerPhone), member(alicePhone)}
	b.HandleEvent(&events.GroupInfo{JID: plainGroup, Promote: []types.JID{ownerPhone}})
	b.HandleMessage(ctx, textMsg(plainGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	if len(nt.sent) != 1 || nt.sent[0].GroupAccess != AccessOwnerAdmin {
		t.Fatalf("after promotion: %+v", nt.sent)
	}
	// Demoted again: back to owner only.
	wa.members[plainGroup] = []types.GroupParticipant{member(ownerPhone), member(alicePhone)}
	b.HandleEvent(&events.GroupInfo{JID: plainGroup, Demote: []types.JID{ownerPhone}})
	b.HandleMessage(ctx, textMsg(plainGroup, alicePhone, "M2", "/zap again"))
	b.Wait()
	if len(nt.sent) != 1 || len(wa.sent) != 1 {
		t.Fatalf("after demotion a trusted sender is refused: %d webhooks, %+v", len(nt.sent), wa.sent)
	}
}

func TestQuotedLookupStaysInTheTriggerChat(t *testing.T) {
	b, _, nt, _ := newOwnerMemberBridge(t)
	ctx := context.Background()
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "SECRET", "owner-member content"))
	// A call in the active group replying to a message id that exists only in the
	// owner-member group must not carry its content.
	call := extMsg(ownerGroup, alicePhone, "C1", "/zap what is this?", &waE2E.ContextInfo{
		StanzaID: proto.String("SECRET"), Participant: proto.String(bobPhone.String()),
	})
	b.HandleMessage(ctx, call)
	b.Wait()
	if len(nt.sent) != 1 || nt.sent[0].Quoted == nil {
		t.Fatalf("want one trigger with a quoted part: %+v", nt.sent)
	}
	if q := nt.sent[0].Quoted; q.Text != "" || q.SenderName != "" {
		t.Fatalf("quoted part leaked another chat's content: %+v", q)
	}
}

func TestOwnerMemberGroupsOffKeepsRefusing(t *testing.T) {
	b, wa, nt, _ := newOwnerBridge(t)
	ctx := context.Background()
	b.HandleMessage(ctx, textMsg(plainGroup, ownerPhone, "M1", "/zap hi"))
	b.Wait()
	if stored(t, b, plainGroup) != 0 || len(nt.sent) != 0 || len(wa.sent) != 1 || wa.sent[0].text != b.RefusalText {
		t.Fatalf("flag off: even the owner is refused and nothing is stored: %d webhooks, %+v", len(nt.sent), wa.sent)
	}
	rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+plainGroup.String()+`","text":"hi"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("flag off: /send want 403, got %d", rec.Code)
	}
}
