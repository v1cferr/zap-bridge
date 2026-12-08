package bridge

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
)

// JIDSet is an allowlist of JIDs. Entries are compared by user and server only, so a
// device-specific JID (user:3@s.whatsapp.net) matches its plain user JID.
type JIDSet map[types.JID]struct{}

// ParseJIDSet parses config entries into a JIDSet, rejecting anything that is not a JID.
func ParseJIDSet(entries []string) (JIDSet, error) {
	set := JIDSet{}
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "@") {
			return nil, fmt.Errorf("%q is not a JID (expected user@server)", raw)
		}
		jid, err := types.ParseJID(raw)
		if err != nil {
			return nil, fmt.Errorf("parse JID %q: %w", raw, err)
		}
		set[normalize(jid)] = struct{}{}
	}
	return set, nil
}

// Has reports whether any of jids is in the set. Empty JIDs never match.
func (s JIDSet) Has(jids ...types.JID) bool {
	for _, jid := range jids {
		if jid.IsEmpty() {
			continue
		}
		if _, ok := s[normalize(jid)]; ok {
			return true
		}
	}
	return false
}

func normalize(jid types.JID) types.JID {
	return types.NewJID(jid.User, jid.Server)
}

// HasPrefix reports whether text starts with prefix, ignoring leading whitespace and
// case, and requiring the prefix to end at a word boundary: with prefix "/zap",
// "  /ZAP what" matches but "/zapper" does not.
func HasPrefix(text, prefix string) bool {
	if prefix == "" {
		return false
	}
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	if len(text) < len(prefix) || !strings.EqualFold(text[:len(prefix)], prefix) {
		return false
	}
	rest := text[len(prefix):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsSpace(r) || unicode.IsPunct(r)
}

// Mentions reports whether any mentioned JID string refers to one of own.
func Mentions(mentioned []string, own ...types.JID) bool {
	ownSet := JIDSet{}
	for _, jid := range own {
		if !jid.IsEmpty() {
			ownSet[normalize(jid)] = struct{}{}
		}
	}
	for _, raw := range mentioned {
		jid, err := types.ParseJID(raw)
		if err != nil {
			continue
		}
		if ownSet.Has(jid) {
			return true
		}
	}
	return false
}
