package wa

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const code = "AbCdEfGhIjKlMnOpQrStUv"

func TestParseInviteCode(t *testing.T) {
	ok := []string{
		code,
		"  " + code + "\n",
		"https://chat.whatsapp.com/" + code,
		"https://chat.whatsapp.com/" + code + "/",
		"https://chat.whatsapp.com/" + code + "?mode=ac_t",
		"https://chat.whatsapp.com/" + code + "#x",
		"http://chat.whatsapp.com/" + code,
		"chat.whatsapp.com/" + code,
		"HTTPS://CHAT.WHATSAPP.COM/" + code,
		"https://chat.whatsapp.com/invite/" + code,
	}
	for _, in := range ok {
		got, err := ParseInviteCode(in)
		if err != nil || got != code {
			t.Errorf("ParseInviteCode(%q) = %q, %v; want %q", in, got, err, code)
		}
	}
	bad := []string{
		"",
		"   ",
		"short",
		"https://chat.whatsapp.com/",
		"https://evil.example/" + code,
		"https://chat.whatsapp.com.evil.example/" + code,
		"https://wa.me/" + code,
		"https://chat.whatsapp.com/" + code + "/extra",
		code + "!",
		"has spaces in it but long enough",
	}
	for _, in := range bad {
		if got, err := ParseInviteCode(in); err == nil {
			t.Errorf("ParseInviteCode(%q) = %q, want error", in, got)
		}
	}
}

type fakeJoiner struct {
	infos  map[string]*types.GroupInfo
	joined []*types.GroupInfo
	joins  []time.Time
}

func (f *fakeJoiner) GetGroupInfoFromLink(_ context.Context, c string) (*types.GroupInfo, error) {
	if info, ok := f.infos[c]; ok {
		return info, nil
	}
	return nil, errors.New("invite link\nrevoked")
}

func (f *fakeJoiner) JoinGroupWithLink(_ context.Context, c string) (types.JID, error) {
	f.joins = append(f.joins, time.Now())
	return f.infos[c].JID, nil
}

func (f *fakeJoiner) GetJoinedGroups(context.Context) ([]*types.GroupInfo, error) {
	return f.joined, nil
}

func group(user, name string) *types.GroupInfo {
	info := &types.GroupInfo{JID: types.NewJID(user, types.GroupServer)}
	info.Name = name
	return info
}

func TestJoin(t *testing.T) {
	family, cousins, old := group("1201", "Family"), group("1202", "Cousins"), group("1203", "Old group")
	f := &fakeJoiner{
		infos: map[string]*types.GroupInfo{
			"FamilyCode0000000000": family,
			"CousinsCode000000000": cousins,
			"OldGroupCode00000000": old,
		},
		joined: []*types.GroupInfo{old},
	}
	args := []string{
		"https://chat.whatsapp.com/FamilyCode0000000000",
		"not a link",
		"OldGroupCode00000000",
		"https://chat.whatsapp.com/RevokedCode000000000",
		"CousinsCode000000000",
		"FamilyCode0000000000", // repeated: already joined above
	}
	var out strings.Builder
	delay := 30 * time.Millisecond
	failed := Join(context.Background(), f, args, delay, &out)

	want := "JOINED 1201@g.us Family\n" +
		"FAILED not a link invite code must be 10-64 letters and digits\n" +
		"ALREADY 1203@g.us Old group\n" +
		"FAILED https://chat.whatsapp.com/RevokedCode000000000 invite link revoked\n" +
		"JOINED 1202@g.us Cousins\n" +
		"ALREADY 1201@g.us Family\n"
	if out.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out.String(), want)
	}
	if failed != 2 {
		t.Fatalf("failed = %d, want 2", failed)
	}
	if len(f.joins) != 2 || f.joins[1].Sub(f.joins[0]) < delay {
		t.Fatalf("want 2 joins at least %s apart, got %v", delay, f.joins)
	}
}
