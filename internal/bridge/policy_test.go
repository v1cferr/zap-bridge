package bridge

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var (
	ownerPhone = types.NewJID("5511999999999", types.DefaultUserServer)
	ownerLID   = types.NewJID("99999999999999", types.HiddenUserServer)
	ownerGroup = types.NewJID("120363000000000003", types.GroupServer)
	plainGroup = types.NewJID("120363000000000004", types.GroupServer)
)

func member(jid types.JID) types.GroupParticipant { return types.GroupParticipant{JID: jid} }

func admin(jid types.JID) types.GroupParticipant {
	return types.GroupParticipant{JID: jid, IsAdmin: true}
}

func TestClassify(t *testing.T) {
	ownerAdmin := &Policy{Mode: ModeOwnerAdmin, Owner: mustSet(ownerPhone, ownerLID), Allow: mustSet(allowedGroup)}
	phoneOnly := &Policy{Mode: ModeOwnerAdmin, Owner: mustSet(ownerPhone)}
	allowlist := &Policy{Mode: ModeAllowlist, Owner: mustSet(ownerPhone, ownerLID), Allow: mustSet(allowedGroup)}
	lidStore := &fakeWA{alts: map[types.JID]types.JID{ownerPhone: ownerLID, ownerLID: ownerPhone}}
	emptyStore := &fakeWA{}

	cases := []struct {
		name    string
		policy  *Policy
		store   *fakeWA
		chat    types.JID
		members []types.GroupParticipant
		want    GroupStatus
	}{
		{"owner admin", ownerAdmin, emptyStore, ownerGroup, []types.GroupParticipant{member(bobPhone), admin(ownerPhone)}, StatusOwnerAdmin},
		{"owner super admin", ownerAdmin, emptyStore, ownerGroup,
			[]types.GroupParticipant{{JID: ownerPhone, IsSuperAdmin: true}}, StatusOwnerAdmin},
		{"owner member only", ownerAdmin, emptyStore, ownerGroup, []types.GroupParticipant{admin(bobPhone), member(ownerPhone)}, StatusOwnerNotAdmin},
		{"owner absent", ownerAdmin, emptyStore, ownerGroup, []types.GroupParticipant{admin(bobPhone)}, StatusOwnerAbsent},
		{"someone else is admin", ownerAdmin, emptyStore, ownerGroup, []types.GroupParticipant{admin(alicePhone)}, StatusOwnerAbsent},
		{"LID-addressed group, owner LID configured", ownerAdmin, emptyStore, ownerGroup, []types.GroupParticipant{admin(ownerLID)}, StatusOwnerAdmin},
		{"LID-addressed group, phone number given by WhatsApp", phoneOnly, emptyStore, ownerGroup,
			[]types.GroupParticipant{{JID: ownerLID, LID: ownerLID, PhoneNumber: ownerPhone, IsAdmin: true}}, StatusOwnerAdmin},
		{"LID-addressed group, resolved through the LID store", phoneOnly, lidStore, ownerGroup, []types.GroupParticipant{admin(ownerLID)}, StatusOwnerAdmin},
		{"LID-addressed group, unknown LID", phoneOnly, emptyStore, ownerGroup, []types.GroupParticipant{admin(ownerLID)}, StatusOwnerAbsent},
		{"device JID of the owner", ownerAdmin, emptyStore, ownerGroup,
			[]types.GroupParticipant{admin(types.JID{User: ownerPhone.User, Server: types.DefaultUserServer, Device: 3})}, StatusOwnerAdmin},
		{"allowlist overrides an absent owner", ownerAdmin, emptyStore, allowedGroup, []types.GroupParticipant{admin(bobPhone)}, StatusAllowlist},
		{"allowlist mode: listed group", allowlist, emptyStore, allowedGroup, nil, StatusAllowlist},
		{"allowlist mode: owner admin is not enough", allowlist, emptyStore, ownerGroup, []types.GroupParticipant{admin(ownerPhone)}, StatusNotAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.policy.Classify(c.chat, c.members, c.policy.ExpandOwner(context.Background(), c.store))
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
			if got.Active() != (c.want == StatusOwnerAdmin || c.want == StatusAllowlist) {
				t.Fatalf("Active()=%v for %q", got.Active(), got)
			}
		})
	}
}

func mustSet(jids ...types.JID) JIDSet {
	set := JIDSet{}
	for _, j := range jids {
		set[normalize(j)] = struct{}{}
	}
	return set
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// newOwnerBridge returns a bridge in owner_admin mode. The bot is in ownerGroup (the
// owner, by LID, is an admin) and in plainGroup (the owner is a plain member).
func newOwnerBridge(t *testing.T) (*Bridge, *fakeWA, *fakeNotifier, *clock) {
	t.Helper()
	b, wa, nt := newTestBridge(t)
	wa.members = map[types.JID][]types.GroupParticipant{
		ownerGroup: {admin(ownerLID), member(alicePhone), member(bobPhone)},
		plainGroup: {member(ownerPhone), admin(bobPhone), member(alicePhone)},
	}
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	b.Policy.Mode = ModeOwnerAdmin
	b.Policy.Allow = JIDSet{}
	b.Policy.Owner = mustSet(ownerPhone, ownerLID)
	b.Policy.Now = clk.Now
	b.RefusalText = "Só funciono em grupos em que o Victor é admin."
	return b, wa, nt, clk
}

func TestStatusCacheAndRefresh(t *testing.T) {
	b, wa, _, clk := newOwnerBridge(t)
	ctx := context.Background()
	if s := b.Policy.Status(ctx, ownerGroup); s != StatusOwnerAdmin {
		t.Fatalf("got %q", s)
	}
	b.Policy.Status(ctx, ownerGroup)
	if wa.lookups != 1 {
		t.Fatalf("second call must hit the cache, got %d lookups", wa.lookups)
	}

	// The owner is demoted: the group event drops the cache and the next use sees it.
	wa.members[ownerGroup] = []types.GroupParticipant{member(ownerLID)}
	b.HandleEvent(&events.GroupInfo{JID: ownerGroup, Demote: []types.JID{ownerLID}})
	if s := b.Policy.Status(ctx, ownerGroup); s != StatusOwnerNotAdmin {
		t.Fatalf("after demote: got %q", s)
	}
	// Promoted again, and the cache expires on its own after StatusTTL.
	wa.members[ownerGroup] = []types.GroupParticipant{admin(ownerLID)}
	clk.Add(StatusTTL + time.Second)
	if s := b.Policy.Status(ctx, ownerGroup); s != StatusOwnerAdmin {
		t.Fatalf("after TTL: got %q", s)
	}

	if s := b.Policy.Status(ctx, otherGroup); s != StatusBotNotInGroup {
		t.Fatalf("group the bot is not in: got %q", s)
	}
	n := wa.lookups
	wa.members[otherGroup] = []types.GroupParticipant{admin(ownerPhone)}
	b.HandleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: otherGroup}})
	if s := b.Policy.Status(ctx, otherGroup); s != StatusOwnerAdmin || wa.lookups != n+1 {
		t.Fatalf("after joining: got %q with %d lookups", s, wa.lookups-n)
	}

	// A failed lookup is neither active nor refusable, and is retried soon.
	b.Policy.ForgetAll()
	wa.lookErr = errors.New("timeout")
	if s := b.Policy.Status(ctx, ownerGroup); s != StatusUnknown || s.Active() || s.Refusable() {
		t.Fatalf("lookup error: got %q", s)
	}
	wa.lookErr = nil
	clk.Add(StatusErrorTTL + time.Second)
	if s := b.Policy.Status(ctx, ownerGroup); s != StatusOwnerAdmin {
		t.Fatalf("after error TTL: got %q", s)
	}
}

func TestOwnerAdminGroupIsServed(t *testing.T) {
	b, wa, nt, _ := newOwnerBridge(t)
	b.HandleMessage(context.Background(), textMsg(ownerGroup, bobPhone, "M1", "hello"))
	b.HandleMessage(context.Background(), textMsg(ownerGroup, alicePhone, "M2", "/zap hi"))
	b.Wait()
	if n := stored(t, b, ownerGroup); n != 2 {
		t.Fatalf("want 2 stored, got %d", n)
	}
	if len(nt.sent) != 1 || len(wa.reactions) != 1 || len(wa.sent) != 0 {
		t.Fatalf("an active group triggers like an allowed one: %d webhooks, %+v, %+v", len(nt.sent), wa.reactions, wa.sent)
	}
	// The allowed_senders check still applies.
	b.HandleMessage(context.Background(), textMsg(ownerGroup, bobPhone, "M3", "/zap me too"))
	b.Wait()
	if len(nt.sent) != 1 || len(wa.sent) != 0 {
		t.Fatal("a sender off the allowlist must not trigger nor be refused in an active group")
	}
}

func TestInactiveGroupRefusesOnce(t *testing.T) {
	b, wa, nt, clk := newOwnerBridge(t)
	ctx := context.Background()
	mentionBot := &waE2E.ContextInfo{MentionedJID: []string{botLID.String()}}

	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "M0", "just chatting"))
	b.Wait()
	if len(wa.sent) != 0 {
		t.Fatal("a message that does not call the bot gets no refusal")
	}

	// Bob is not an allowed sender: anyone calling the bot gets the refusal.
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "M1", "/zap hi"))
	b.HandleMessage(ctx, extMsg(plainGroup, alicePhone, "M2", "@bot hi", mentionBot))
	b.Wait()
	if len(wa.sent) != 1 {
		t.Fatalf("want exactly one refusal within the hour, got %+v", wa.sent)
	}
	got := wa.sent[0]
	if got.chat != plainGroup || got.text != b.RefusalText || got.quote == nil || got.quote.ID != "M1" || got.quote.Sender != bobPhone.String() {
		t.Fatalf("refusal must quote the call: %+v", got)
	}
	if len(nt.sent) != 0 || len(wa.reactions) != 0 {
		t.Fatal("a refused call must not react nor call the webhook")
	}
	if stored(t, b, plainGroup) != 0 {
		t.Fatal("nothing from an inactive group may be stored")
	}

	clk.Add(RefusalInterval + time.Second)
	b.HandleMessage(ctx, textMsg(plainGroup, bobPhone, "M3", "/zap again"))
	b.Wait()
	if len(wa.sent) != 2 || wa.sent[1].quote.ID != "M3" {
		t.Fatalf("a refusal is allowed again after the interval, got %+v", wa.sent)
	}
}

func TestAllowlistModeNeverRefuses(t *testing.T) {
	b, wa, nt := newTestBridge(t)
	wa.members = map[types.JID][]types.GroupParticipant{otherGroup: {admin(ownerPhone)}}
	b.RefusalText = "no"
	b.HandleMessage(context.Background(), textMsg(otherGroup, alicePhone, "M1", "/zap hi"))
	b.Wait()
	if len(wa.sent) != 0 || len(nt.sent) != 0 || wa.lookups != 0 {
		t.Fatalf("allowlist mode ignores other groups silently, without lookups: %+v", wa.sent)
	}
}

func TestSendAndMessagesRefuseInactiveGroup(t *testing.T) {
	b, wa, _, _ := newOwnerBridge(t)
	for _, chat := range []types.JID{plainGroup, otherGroup} {
		rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+chat.String()+`","text":"hi"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("/send %s: want 403, got %d", chat, rec.Code)
		}
		rec, _ = doJSON(t, b.Handler(), "GET", "/messages?chat="+chat.String(), "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("/messages %s: want 403, got %d", chat, rec.Code)
		}
	}
	if len(wa.sent) != 0 {
		t.Fatal("nothing may be sent to an inactive group")
	}
	rec, _ := doJSON(t, b.Handler(), "POST", "/send", `{"chat":"`+ownerGroup.String()+`","text":"hi"}`)
	if rec.Code != http.StatusOK || len(wa.sent) != 1 {
		t.Fatalf("/send to an active group: want 200, got %d", rec.Code)
	}
}
