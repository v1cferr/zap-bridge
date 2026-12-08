package bridge

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestHasPrefix(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"/zap what time is it", true},
		{"/zap", true},
		{"/ZAP shout", true},
		{"/Zap mixed", true},
		{"   /zap leading spaces", true},
		{"\n\t/zap leading newline and tab", true},
		{"/zap\nmultiline", true},
		{"/zap, with punctuation", true},
		{"/zapper", false},
		{"zap no slash", false},
		{"hey /zap in the middle", false},
		{"", false},
		{"   ", false},
		{"/za", false},
	}
	for _, c := range cases {
		if got := HasPrefix(c.text, "/zap"); got != c.want {
			t.Errorf("HasPrefix(%q) = %v, want %v", c.text, got, c.want)
		}
	}
	if HasPrefix("/zap hi", "") {
		t.Error("empty prefix must never match")
	}
}

func TestMentions(t *testing.T) {
	own := types.NewJID("5511900000000", types.DefaultUserServer)
	ownLID := types.NewJID("98765432101234", types.HiddenUserServer)

	cases := []struct {
		name      string
		mentioned []string
		want      bool
	}{
		{"phone JID", []string{"5511900000000@s.whatsapp.net"}, true},
		{"LID", []string{"98765432101234@lid"}, true},
		{"among others", []string{"1@s.whatsapp.net", "5511900000000@s.whatsapp.net"}, true},
		{"device JID", []string{"5511900000000:7@s.whatsapp.net"}, true},
		{"someone else", []string{"5511911111111@s.whatsapp.net"}, false},
		{"same user, other server", []string{"5511900000000@lid"}, false},
		{"none", nil, false},
		{"garbage", []string{"not a jid"}, false},
	}
	for _, c := range cases {
		if got := Mentions(c.mentioned, own, ownLID); got != c.want {
			t.Errorf("%s: Mentions(%v) = %v, want %v", c.name, c.mentioned, got, c.want)
		}
	}
	if Mentions([]string{"@s.whatsapp.net"}, types.EmptyJID) {
		t.Error("empty own JID must not match")
	}
}

func TestJIDSet(t *testing.T) {
	set, err := ParseJIDSet([]string{"5511999999999@s.whatsapp.net", " 123456789012345@lid ", ""})
	if err != nil {
		t.Fatal(err)
	}
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789012345", types.HiddenUserServer)
	other := types.NewJID("5511888888888", types.DefaultUserServer)

	if !set.Has(phone) || !set.Has(lid) {
		t.Fatal("phone JID and LID must both be accepted")
	}
	if !set.Has(types.JID{User: "5511999999999", Server: types.DefaultUserServer, Device: 3}) {
		t.Fatal("device JID must match its user")
	}
	if set.Has(other) || set.Has(types.EmptyJID) {
		t.Fatal("unknown and empty JIDs must not match")
	}
	// A LID-addressed message from an allowed phone user matches through SenderAlt.
	unknownLID := types.NewJID("555", types.HiddenUserServer)
	if !set.Has(unknownLID, phone) {
		t.Fatal("any matching alternative must be enough")
	}
	if _, err := ParseJIDSet([]string{"5511999999999"}); err == nil {
		t.Fatal("bare phone number must be rejected")
	}
}
