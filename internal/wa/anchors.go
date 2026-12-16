package wa

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// anchorFlushInterval is the shortest time between two anchor writes:
	// it limits writes to a SQLite file that may sit on a network volume. A
	// crash loses at most the anchors noted since the last write.
	anchorFlushInterval = 3 * time.Minute
	// anchorPollInterval is how often Run asks the batcher whether a write is
	// due. It is finer than anchorFlushInterval because a ticker of exactly
	// that period fires slightly before the previous write's age reaches it,
	// which would skip every other write; the interval throttle, not this
	// poll, bounds the write rate.
	anchorPollInterval = anchorFlushInterval / 6
)

// anchorStore is the part of *store.Store the batcher uses.
type anchorStore interface {
	UpsertAnchorsBatch(ctx context.Context, byUser map[string][]store.Anchor) (map[string][]store.Anchor, error)
	Anchor(ctx context.Context, userID, chatJID string) (store.Anchor, bool, error)
	Anchors(ctx context.Context, userID string) ([]store.Anchor, error)
}

// anchorBatcher keeps each user's newest anchor per chat in memory and writes
// the dirty ones to the store in one batch at most once per anchorFlushInterval,
// never one write per message. The anchors hold no message content; chat ids
// are personal data and never logged.
type anchorBatcher struct {
	st  anchorStore
	now func() time.Time
	// interval and pollEvery default to the constants; tests shorten the poll.
	interval  time.Duration
	pollEvery time.Duration

	// flushMu serializes flushes, so one snapshot is in flight at a time.
	flushMu sync.Mutex

	mu sync.Mutex
	// pending holds the dirty anchors: user id, then chat jid.
	pending map[string]map[string]store.Anchor
	// dropped counts the invalid anchors Note refused.
	dropped atomic.Uint64
	// lastFlush is the time of the last successful write; zero before the first.
	lastFlush time.Time
	// onFlush runs after each successful write, outside mu; nullable.
	onFlush func(ctx context.Context)
}

func newAnchorBatcher(st anchorStore, now func() time.Time) *anchorBatcher {
	if now == nil {
		now = time.Now
	}

	return &anchorBatcher{
		st:        st,
		now:       now,
		interval:  anchorFlushInterval,
		pollEvery: anchorPollInterval,
		pending:   make(map[string]map[string]store.Anchor),
	}
}

// Note records an anchor in memory and marks it dirty; it never writes. Per
// chat the newest time wins, and the first of two equal times stays, as in the
// store. An anchor the store would refuse (store.Anchor.Validate) is dropped and
// counted: the store refuses a whole batch that holds one, which would block
// every later write. Per user at most store.MaxAnchorsPerUser anchors are held
// (a store that stays down must not grow memory): the oldest time goes first.
func (b *anchorBatcher) Note(userID string, a store.Anchor) {
	if err := a.Validate(b.now()); err != nil {
		b.dropped.Add(1)
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	chats := b.pending[userID]
	if chats == nil {
		chats = make(map[string]store.Anchor)
		b.pending[userID] = chats
	}

	if cur, ok := chats[a.ChatJID]; ok {
		if a.TS > cur.TS {
			chats[a.ChatJID] = a
		}

		return
	}

	if len(chats) >= store.MaxAnchorsPerUser {
		oldest := oldestAnchor(chats)
		if a.TS <= oldest.TS {
			return
		}

		delete(chats, oldest.ChatJID)
	}

	chats[a.ChatJID] = a
}

// oldestAnchor returns the anchor to evict first: the smallest time, the
// greatest chat id on a tie (the store keeps the same ones).
func oldestAnchor(chats map[string]store.Anchor) store.Anchor {
	var (
		oldest store.Anchor
		found  bool
	)

	for _, a := range chats {
		if !found || a.TS < oldest.TS || (a.TS == oldest.TS && a.ChatJID > oldest.ChatJID) {
			oldest, found = a, true
		}
	}

	return oldest
}

// Dropped returns how many invalid anchors Note refused since start. It carries
// no chat id: it is meant for a metric.
func (b *anchorBatcher) Dropped() uint64 { return b.dropped.Load() }

// Lookup returns the anchor of a chat from memory, else from the store.
func (b *anchorBatcher) Lookup(ctx context.Context, userID, chatJID string) (store.Anchor, bool, error) {
	b.mu.Lock()
	a, ok := b.pending[userID][chatJID]
	b.mu.Unlock()

	if ok {
		return a, true, nil
	}

	return b.st.Anchor(ctx, userID, chatJID)
}

// Tick writes every dirty user in one batch, unless the last write is younger
// than the flush interval. A failed write does not start the interval, so the
// next call retries.
func (b *anchorBatcher) Tick(ctx context.Context) error {
	return b.flush(ctx, true, nil)
}

// FlushAll writes every dirty user now, ignoring the interval (graceful stop).
func (b *anchorBatcher) FlushAll(ctx context.Context) error {
	return b.flush(ctx, false, nil)
}

// FlushUser writes one user's dirty anchors now, ignoring the interval (idle
// disconnect). It must not run for a user being deleted: see Forget.
func (b *anchorBatcher) FlushUser(ctx context.Context, userID string) error {
	return b.flush(ctx, false, func(id string) bool { return id == userID })
}

// Forget drops a user's pending anchors without writing them (unlink, session
// death). A flush already in flight still writes its snapshot. Callers delete
// the user row first (store.DeleteUser), then call Forget and unlink: the
// store skips anchors of a user with no row inside its write transaction, so a
// racing flush cannot resurrect the data. Forget before the delete leaves that
// window open.
func (b *anchorBatcher) Forget(userID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.pending, userID)
}

// Run polls Tick until ctx ends. It does not flush on exit: graceful stop calls
// FlushAll while the store is still open.
func (b *anchorBatcher) Run(ctx context.Context) {
	t := time.NewTicker(b.pollEvery)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := b.Tick(ctx); err != nil {
				slog.WarnContext(ctx, "anchor flush failed, will retry", slog.Any("error", err))
			}
		}
	}
}

// flush writes a snapshot of the dirty anchors (those of users accepted by
// pick; all when nil). Once the store answers, each snapshotted anchor leaves
// memory unless a newer one was noted meanwhile. An anchor the store skipped
// (a newer one is stored) leaves memory too, so the next Lookup reads the
// stored one. On failure everything stays dirty.
func (b *anchorBatcher) flush(ctx context.Context, throttled bool, pick func(userID string) bool) error {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	snapshot := b.snapshot(throttled, pick)
	if len(snapshot) == 0 {
		return nil
	}

	if _, err := b.st.UpsertAnchorsBatch(ctx, snapshot); err != nil {
		return fmt.Errorf("wa: flush anchors: %w", err)
	}

	b.mu.Lock()

	b.lastFlush = b.now()

	for userID, written := range snapshot {
		for _, a := range written {
			if cur, ok := b.pending[userID][a.ChatJID]; ok && cur.TS <= a.TS {
				delete(b.pending[userID], a.ChatJID)
			}
		}

		if len(b.pending[userID]) == 0 {
			delete(b.pending, userID)
		}
	}

	b.mu.Unlock()

	if b.onFlush != nil {
		b.onFlush(ctx)
	}

	return nil
}

// snapshot copies the dirty anchors to write, or returns nil when none is due.
func (b *anchorBatcher) snapshot(throttled bool, pick func(userID string) bool) map[string][]store.Anchor {
	b.mu.Lock()
	defer b.mu.Unlock()

	if throttled && !b.lastFlush.IsZero() && b.now().Sub(b.lastFlush) < b.interval {
		return nil
	}

	var out map[string][]store.Anchor

	for userID, chats := range b.pending {
		if len(chats) == 0 || (pick != nil && !pick(userID)) {
			continue
		}

		if out == nil {
			out = make(map[string][]store.Anchor)
		}

		for _, a := range chats {
			out[userID] = append(out[userID], a)
		}
	}

	return out
}
