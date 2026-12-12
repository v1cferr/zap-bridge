package wa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

var inviteCodeRe = regexp.MustCompile(`^[A-Za-z0-9]{10,64}$`)

// ParseInviteCode extracts the invite code from a group invite link or a bare code.
// Accepted forms:
//
//	https://chat.whatsapp.com/<code>
//	http://chat.whatsapp.com/<code>, chat.whatsapp.com/<code>
//	https://chat.whatsapp.com/invite/<code>
//	<code>
//
// A query string, fragment or trailing slash is ignored.
func ParseInviteCode(arg string) (string, error) {
	s := strings.TrimSpace(arg)
	if s == "" {
		return "", errors.New("empty invite link")
	}
	if strings.Contains(s, "/") {
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		u, err := url.Parse(s)
		if err != nil {
			return "", errors.New("not a valid invite link")
		}
		if !strings.EqualFold(u.Hostname(), "chat.whatsapp.com") {
			return "", errors.New("not a chat.whatsapp.com invite link")
		}
		s = strings.Trim(u.Path, "/")
		s = strings.TrimPrefix(s, "invite/")
	}
	if !inviteCodeRe.MatchString(s) {
		return "", errors.New("invite code must be 10-64 letters and digits")
	}
	return s, nil
}

// Joiner is the part of *whatsmeow.Client that Join needs.
type Joiner interface {
	GetGroupInfoFromLink(ctx context.Context, code string) (*types.GroupInfo, error)
	JoinGroupWithLink(ctx context.Context, code string) (types.JID, error)
	GetJoinedGroups(ctx context.Context) ([]*types.GroupInfo, error)
}

// Join joins every group in args (links or bare codes) and writes one line per
// argument to out:
//
//	JOINED <jid> <name>
//	ALREADY <jid> <name>
//	FAILED <arg> <error>
//
// It keeps going past failures, waits delay between actual joins to stay
// low-volume, and returns how many arguments failed. Lines only ever repeat the
// argument as the user passed it, never a code on its own.
func Join(ctx context.Context, cli Joiner, args []string, delay time.Duration, out io.Writer) (failed int) {
	member := map[types.JID]bool{}
	if groups, err := cli.GetJoinedGroups(ctx); err == nil {
		for _, g := range groups {
			member[g.JID] = true
		}
	}
	joinedOnce := false
	for _, arg := range args {
		fail := func(err error) {
			failed++
			_, _ = fmt.Fprintf(out, "FAILED %s %s\n", arg, oneLine(err))
		}
		code, err := ParseInviteCode(arg)
		if err != nil {
			fail(err)
			continue
		}
		info, err := cli.GetGroupInfoFromLink(ctx, code)
		if err != nil {
			fail(err)
			continue
		}
		if member[info.JID] {
			_, _ = fmt.Fprintf(out, "ALREADY %s %s\n", info.JID, info.Name)
			continue
		}
		if joinedOnce {
			select {
			case <-ctx.Done():
				fail(ctx.Err())
				continue
			case <-time.After(delay):
			}
		}
		joinedOnce = true
		jid, err := cli.JoinGroupWithLink(ctx, code)
		if err != nil {
			fail(err)
			continue
		}
		if jid.IsEmpty() {
			jid = info.JID
		}
		member[jid] = true
		_, _ = fmt.Fprintf(out, "JOINED %s %s\n", jid, info.Name)
	}
	return failed
}

func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
