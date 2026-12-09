package bridge

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// ErrNotInGroup is what GroupSource.GroupParticipants returns when the bot is not a
// member of the group (or the group does not exist).
var ErrNotInGroup = errors.New("bot is not in the group")

// Group policy modes. They match the group_policy config values.
const (
	ModeAllowlist  = "allowlist"
	ModeOwnerAdmin = "owner_admin"
)

// How long a group's status is trusted. Group events invalidate it sooner; the TTL
// only covers events missed while disconnected. A failed lookup is retried sooner.
const (
	StatusTTL      = time.Hour
	StatusErrorTTL = time.Minute
)

// GroupStatus says whether the bridge serves a chat, and why.
type GroupStatus int

// Group statuses. Only StatusOwnerAdmin and StatusAllowlist are active.
const (
	StatusUnknown       GroupStatus = iota // the group lookup failed
	StatusOwnerAdmin                       // an owner is an admin or super admin
	StatusAllowlist                        // listed in allowed_groups
	StatusNotAllowed                       // allowlist mode, not listed (or not a group)
	StatusOwnerNotAdmin                    // an owner is a member, but not an admin
	StatusOwnerAbsent                      // no owner is a member
	StatusBotNotInGroup                    // the bot is not a member
)

// Active reports whether the bridge stores, triggers and sends in the chat.
func (s GroupStatus) Active() bool { return s == StatusOwnerAdmin || s == StatusAllowlist }

// Refusable reports whether a call to the bot in the chat gets the refusal reply.
// Only groups the bridge positively knows it must not serve qualify; a failed
// lookup stays silent.
func (s GroupStatus) Refusable() bool { return s == StatusOwnerNotAdmin || s == StatusOwnerAbsent }

func (s GroupStatus) String() string {
	switch s {
	case StatusOwnerAdmin:
		return "owner admin"
	case StatusAllowlist:
		return "allowlist"
	case StatusNotAllowed:
		return "not in allowed_groups"
	case StatusOwnerNotAdmin:
		return "owner not admin"
	case StatusOwnerAbsent:
		return "owner not in group"
	case StatusBotNotInGroup:
		return "bot not in group"
	default:
		return "lookup failed"
	}
}

// GroupSource is the part of the WhatsApp client the policy needs.
type GroupSource interface {
	// GroupParticipants returns the group's members, or ErrNotInGroup.
	GroupParticipants(ctx context.Context, chat types.JID) ([]types.GroupParticipant, error)
	// AltJID returns the other address of a user (the LID for a phone JID and the
	// other way round) from the local LID store, or an empty JID when it is unknown.
	AltJID(ctx context.Context, jid types.JID) types.JID
}

// Policy decides which groups the bridge serves.
type Policy struct {
	// Mode is ModeAllowlist or ModeOwnerAdmin.
	Mode string
	// Allow lists groups that are always served.
	Allow JIDSet
	// Owner holds the owner's phone JID and LID (ModeOwnerAdmin).
	Owner JIDSet
	// WA looks groups up. It is unused in ModeAllowlist.
	WA  GroupSource
	Log *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	cache map[types.JID]cachedStatus
}

type cachedStatus struct {
	status  GroupStatus
	expires time.Time
}

func (p *Policy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Status returns the chat's status, from the cache when it is fresh and otherwise by
// looking the group up.
func (p *Policy) Status(ctx context.Context, chat types.JID) GroupStatus {
	if chat.Server != types.GroupServer {
		return StatusNotAllowed
	}
	if p.Allow.Has(chat) {
		return StatusAllowlist
	}
	if p.Mode != ModeOwnerAdmin {
		return StatusNotAllowed
	}
	chat = normalize(chat)
	p.mu.Lock()
	c, ok := p.cache[chat]
	p.mu.Unlock()
	if ok && p.now().Before(c.expires) {
		return c.status
	}

	status, ttl := p.lookup(ctx, chat), StatusTTL
	if status == StatusUnknown {
		ttl = StatusErrorTTL
	}
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[types.JID]cachedStatus{}
	}
	p.cache[chat] = cachedStatus{status: status, expires: p.now().Add(ttl)}
	p.mu.Unlock()
	return status
}

func (p *Policy) lookup(ctx context.Context, chat types.JID) GroupStatus {
	members, err := p.WA.GroupParticipants(ctx, chat)
	if errors.Is(err, ErrNotInGroup) {
		return StatusBotNotInGroup
	}
	if err != nil {
		if p.Log != nil {
			p.Log.Warn("group lookup failed", "chat", chat.String(), "err", err)
		}
		return StatusUnknown
	}
	status := p.Classify(chat, members, p.ExpandOwner(ctx, p.WA))
	if p.Log != nil {
		p.Log.Info("group status", "chat", chat.String(), "status", status.String(), "active", status.Active())
	}
	return status
}

// ExpandOwner returns the owner set plus the alternate address of each entry that the
// LID store knows, so an owner configured by one form still matches the other.
func (p *Policy) ExpandOwner(ctx context.Context, alt GroupSource) JIDSet {
	out := JIDSet{}
	for jid := range p.Owner {
		out[jid] = struct{}{}
		if a := alt.AltJID(ctx, jid); !a.IsEmpty() {
			out[normalize(a)] = struct{}{}
		}
	}
	return out
}

// Classify decides a group's status from its member list. owner is the owner set,
// usually expanded with ExpandOwner. It does no I/O.
func (p *Policy) Classify(chat types.JID, members []types.GroupParticipant, owner JIDSet) GroupStatus {
	if p.Allow.Has(chat) {
		return StatusAllowlist
	}
	if p.Mode != ModeOwnerAdmin {
		return StatusNotAllowed
	}
	status := StatusOwnerAbsent
	for _, m := range members {
		if !owner.Has(m.JID, m.PhoneNumber, m.LID) {
			continue
		}
		if m.IsAdmin || m.IsSuperAdmin {
			return StatusOwnerAdmin
		}
		status = StatusOwnerNotAdmin
	}
	return status
}

// Forget drops the cached status of chat, so the next use looks it up again.
func (p *Policy) Forget(chat types.JID) {
	p.mu.Lock()
	delete(p.cache, normalize(chat))
	p.mu.Unlock()
}

// ForgetAll drops every cached status, for example after a reconnect, when group
// events may have been missed.
func (p *Policy) ForgetAll() {
	p.mu.Lock()
	p.cache = nil
	p.mu.Unlock()
}
