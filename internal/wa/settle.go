package wa

import (
	"context"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
)

// Settler watches the event stream so a one-shot command (login, groups, join) can
// wait for the session's background work to finish before it disconnects.
//
// Right after connecting, whatsmeow keeps working in the background: the server
// replays missed events (ending with OfflineSyncCompleted), and when the phone
// shares app-state keys, whatsmeow fetches every app-state patch in turn. Cutting
// the socket in the middle of that logs "websocket disconnected before info query
// returned response", and closing the database right after logs "sql: database is
// closed". Waiting for both to finish, then for a short quiet period, avoids both.
type Settler struct {
	mu          sync.Mutex
	lastEvent   time.Time
	offlineDone bool
	// appState tracks the patches of an app-state fetch in progress: nil when no
	// fetch was seen, otherwise the patches that already finished (or failed).
	appState map[appstate.WAPatchName]bool
	changed  chan struct{}
}

// NewSettler returns a Settler. Pass its Observe method to AddEventHandler before Connect.
func NewSettler() *Settler {
	return &Settler{lastEvent: time.Now(), changed: make(chan struct{}, 1)}
}

// Observe records one event. It is safe to call from whatsmeow's event goroutine.
func (s *Settler) Observe(evt any) {
	s.mu.Lock()
	s.lastEvent = time.Now()
	switch e := evt.(type) {
	case *events.OfflineSyncCompleted:
		s.offlineDone = true
	case *events.AppStateSyncComplete:
		s.markPatch(e.Name)
	case *events.AppStateSyncError:
		s.markPatch(e.Name)
	}
	s.mu.Unlock()
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *Settler) markPatch(name appstate.WAPatchName) {
	if s.appState == nil {
		s.appState = map[appstate.WAPatchName]bool{}
	}
	s.appState[name] = true
}

// busy reports whether background work is known to be pending, and how long ago the
// last event arrived.
func (s *Settler) busy(now time.Time) (pending bool, idle time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending = !s.offlineDone
	if s.appState != nil {
		for _, name := range appstate.AllPatchNames {
			if !s.appState[name] {
				pending = true
			}
		}
	}
	return pending, now.Sub(s.lastEvent)
}

// Wait blocks until no background work is pending and no event arrived for quiet,
// or until maxWait has passed, or ctx ends. It never fails: settling is best effort.
func (s *Settler) Wait(ctx context.Context, quiet, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	tick := time.NewTicker(min(quiet/4, 250*time.Millisecond) + time.Millisecond)
	defer tick.Stop()
	for {
		now := time.Now()
		if pending, idle := s.busy(now); (!pending && idle >= quiet) || !now.Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.changed:
		}
	}
}
