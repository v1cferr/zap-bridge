package bridge

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// DefaultWatchdogMaxPending bounds how many unanswered calls the watchdog tracks.
const DefaultWatchdogMaxPending = 256

// Watchdog settings. A call admitted to the webhook stays pending until a POST /send to
// its chat quotes it. After Timeout the same payload is sent again once with retry = 1;
// after another Timeout the call gets Text, quoting it, and is forgotten. Pending calls
// live in memory only: a restart forgets them, and nothing is re-sent for them.
type Watchdog struct {
	// Timeout is how long a call waits for an answer, per stage. Zero disables the watchdog.
	Timeout time.Duration
	// Text is the reply sent after the second timeout. Empty sends nothing.
	Text string
	// MaxPending bounds the tracked calls; when full, the oldest is dropped.
	// Zero means DefaultWatchdogMaxPending.
	MaxPending int
	// Now is the clock; nil means time.Now. Tests replace it.
	Now func() time.Time
}

// Watchdog stages.
const (
	watchAwaiting = iota // the webhook was sent once
	watchRetried         // the webhook was sent again with retry = 1
)

// pendingCall is a call the watchdog waits on.
type pendingCall struct {
	// chat is where replies are sent (as the call came in); key is the stored chat id.
	chat     types.JID
	isGroup  bool
	payload  TriggerPayload
	quote    *store.Message
	sender   types.JID
	stage    int
	deadline time.Time
	added    time.Time
}

func (w *Watchdog) enabled() bool { return w != nil && w.Timeout > 0 }

func (w *Watchdog) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func pendingKey(chat, id string) string { return chat + "\x00" + id }

// watch starts tracking a call that was just handed to the webhook.
func (b *Bridge) watch(info types.MessageInfo, p TriggerPayload) {
	w := b.Watchdog
	if !w.enabled() {
		return
	}
	now := w.now()
	limit := w.MaxPending
	if limit <= 0 {
		limit = DefaultWatchdogMaxPending
	}
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	if b.pending == nil {
		b.pending = map[string]*pendingCall{}
	}
	for len(b.pending) >= limit {
		oldest := ""
		for k, c := range b.pending {
			if oldest == "" || c.added.Before(b.pending[oldest].added) {
				oldest = k
			}
		}
		c := b.pending[oldest]
		delete(b.pending, oldest)
		b.Log.Warn("watchdog full, forgetting oldest call", "chat", redactChat(c.payload.Chat), "id", c.payload.ID)
	}
	b.pending[pendingKey(p.Chat, p.ID)] = &pendingCall{
		chat: info.Chat, isGroup: info.IsGroup, payload: p, quote: quoteOf(info, p.Text),
		sender: info.Sender.ToNonAD(), stage: watchAwaiting, deadline: now.Add(w.Timeout), added: now,
	}
}

// answered stops tracking a call: a POST /send to its chat quoted it. chat is the
// stored chat id. A call no longer pending (never tracked, or already given up on) is
// ignored, so a late answer goes through like any other send.
func (b *Bridge) answered(chat, id string) {
	if id == "" {
		return
	}
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	delete(b.pending, pendingKey(chat, id))
}

// pendingCount is how many calls the watchdog is waiting on.
func (b *Bridge) pendingCount() int {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	return len(b.pending)
}

// runWatchdog checks the pending calls every interval until ctx ends.
func (b *Bridge) runWatchdog(ctx context.Context) {
	interval := min(max(b.Watchdog.Timeout/10, time.Second), 15*time.Second)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.sweepWatchdog(ctx)
		}
	}
}

// sweepWatchdog acts on every pending call whose deadline has passed: the first time it
// re-sends the webhook with retry = 1, the second time it sends the watchdog text and
// forgets the call. A chat that is no longer served gets nothing and is forgotten. The
// retry is not a new call: it costs no quota and sends no ntfy notice.
func (b *Bridge) sweepWatchdog(ctx context.Context) {
	w := b.Watchdog
	if !w.enabled() {
		return
	}
	now := w.now()
	var retry, apologize []*pendingCall
	b.pendingMu.Lock()
	for k, c := range b.pending {
		if now.Before(c.deadline) {
			continue
		}
		switch c.stage {
		case watchAwaiting:
			c.stage, c.deadline = watchRetried, now.Add(w.Timeout)
			retry = append(retry, c)
		default:
			delete(b.pending, k)
			apologize = append(apologize, c)
		}
	}
	b.pendingMu.Unlock()

	for _, c := range retry {
		if !b.stillServed(ctx, c) {
			b.answered(c.payload.Chat, c.payload.ID)
			b.Log.Info("watchdog: chat no longer served, dropping call", "chat", redactChat(c.payload.Chat), "id", c.payload.ID)
			continue
		}
		p := c.payload
		p.Retry = 1
		b.Log.Warn("watchdog: no answer, re-sending webhook", "chat", redactChat(p.Chat), "id", p.ID,
			"after", w.Timeout.String())
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			// Webhook.Send logs every failure itself.
			_ = b.Notifier.Send(ctx, p)
		}()
	}
	for _, c := range apologize {
		if !b.stillServed(ctx, c) {
			b.Log.Info("watchdog: chat no longer served, dropping call", "chat", redactChat(c.payload.Chat), "id", c.payload.ID)
			continue
		}
		b.Log.Warn("watchdog: no answer after retry, giving up", "chat", redactChat(c.payload.Chat), "id", c.payload.ID,
			"after", (2 * w.Timeout).String(), "reply", w.Text != "")
		if w.Text == "" {
			continue
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			if _, err := b.WA.SendText(ctx, c.chat, w.Text, c.quote); err != nil {
				b.Log.Warn("send watchdog reply", "chat", redactChat(c.payload.Chat), "id", c.payload.ID, "err", err)
				return
			}
			if err := b.WA.React(ctx, c.chat, c.sender, c.payload.ID, ""); err != nil {
				b.Log.Warn("clear pending reaction", "chat", redactChat(c.payload.Chat), "id", c.payload.ID, "err", err)
			}
		}()
	}
}

// stillServed reports whether the bridge may still speak in a pending call's chat: a
// served group, or a dm_targets chat.
func (b *Bridge) stillServed(ctx context.Context, c *pendingCall) bool {
	if c.isGroup {
		return b.Policy.Status(ctx, c.chat).Served()
	}
	_, ok := b.dmChat(ctx, c.chat)
	return ok
}
