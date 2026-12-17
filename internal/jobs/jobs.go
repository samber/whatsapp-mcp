// Package jobs runs the background cleanup of spec §10: hourly removal of the
// authorization server's expired rows (tokens, sign-ins in progress, client
// assertion ids) and of the WhatsApp devices no user references, and a daily purge of inactive users (user rows deleted
// first, then the WhatsApp device unlinked), unused clients and waitlist emails
// older than 365 days. It also flushes
// the batched last_seen_at updates every minute.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
)

const (
	// cleanupInterval is the spec's hourly sweep of expired rows (§10).
	cleanupInterval = time.Hour
	// purgeInterval is the spec's daily purge of inactive users (§10).
	purgeInterval = 24 * time.Hour
	// touchFlushInterval is how often accumulated last_seen_at updates reach the
	// database: one transaction a minute whatever the traffic. The inactivity
	// purge counts in days, so the lag is harmless.
	touchFlushInterval = time.Minute
	// inactivityWindow is the 180-day inactivity limit of spec §10; it also
	// matches the refresh token lifetime, so a purged user holds no live grant.
	inactivityWindow = 180 * 24 * time.Hour
	// neverUsedClientWindow purges clients that never obtained a token after a
	// day: anyone can create them without authenticating (DCR, CIMD lookups),
	// and a real client finishes its first sign-in within minutes.
	neverUsedClientWindow = 24 * time.Hour
	// waitlistRetention is how long a waitlist email is kept: long enough to
	// reach people when sending opens, bounded for data minimization.
	waitlistRetention = 365 * 24 * time.Hour
	// reasonInactive is the "user disconnected" log reason of the inactivity
	// purge.
	reasonInactive = "inactive"
)

// Unlinker ends a user whose rows were already deleted: it forgets their
// pending anchors, logs a live device out, closes the session and deletes the
// whatsmeow device deviceJID (empty when none was linked). The WhatsApp
// session manager implements it.
type Unlinker interface {
	Release(ctx context.Context, userID, deviceJID string) error
}

// AuthRows is the cleanup of the shared authorization server's tables;
// *mcpauth.Store implements it.
type AuthRows interface {
	DeleteExpired(ctx context.Context, now time.Time) (int, error)
	PurgeUnusedClients(ctx context.Context, usedBefore, neverUsedBefore time.Time) (int, error)
}

// Observer receives the counts the census job reads, for metrics;
// *obs.Metrics implements it.
type Observer interface {
	Census(c store.Census)
}

// noObserver drops every event.
type noObserver struct{}

func (noObserver) Census(store.Census) {}

// Option configures Run.
type Option func(*runner)

// WithObserver reports the census counts to o.
func WithObserver(o Observer) Option {
	return func(r *runner) { r.obs = o }
}

// runner carries what the options set.
type runner struct {
	obs Observer
}

// Run performs the cleanup, the purge and the census once, then every job on
// its interval, until ctx is done. The first pass runs at start so frequent
// restarts never skip the daily purge. The last_seen_at flush has no first
// pass: nothing is pending at start. The census follows each flush, so its
// active-user counts are as fresh as the database. It shares this goroutine
// with the purge, so a flush and a purge never overlap. now is the clock;
// time.Now in production.
func Run(ctx context.Context, st *store.Store, auth AuthRows, ul Unlinker, now func() time.Time, opts ...Option) {
	r := &runner{obs: noObserver{}}

	for _, opt := range opts {
		opt(r)
	}

	var orphans orphanSweeper

	cleanupPass(ctx, st, auth, &orphans, now)
	purge(ctx, st, auth, ul, now)
	r.census(ctx, st, now)

	flush := time.NewTicker(touchFlushInterval)
	defer flush.Stop()

	hourly := time.NewTicker(cleanupInterval)
	defer hourly.Stop()

	daily := time.NewTicker(purgeInterval)
	defer daily.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			flushTouches(ctx, st)
			r.census(ctx, st, now)
		case <-hourly.C:
			cleanupPass(ctx, st, auth, &orphans, now)
		case <-daily.C:
			purge(ctx, st, auth, ul, now)
		}
	}
}

// flushTouches writes the pending last_seen_at updates. A failure keeps them
// pending for the next tick and for the flush in Store.Close.
func flushTouches(ctx context.Context, st *store.Store) {
	if err := st.FlushTouches(ctx); err != nil {
		logError(ctx, "jobs: flush last seen", err)
	}
}

// census reads the aggregate counts for the gauges. A failure is logged and
// the gauges keep their last values until the next tick.
func (r *runner) census(ctx context.Context, st *store.Store, now func() time.Time) {
	c, err := st.Census(ctx, now())
	if err != nil {
		logError(ctx, "jobs: census", err)
		return
	}

	r.obs.Census(c)
}

// cleanupPass is the hourly job: the expired authorization rows, then the
// orphan devices.
func cleanupPass(ctx context.Context, st *store.Store, auth AuthRows, orphans *orphanSweeper, now func() time.Time) {
	cleanup(ctx, auth, now)
	orphans.sweep(ctx, st)
}

// orphanSweeper deletes the whatsmeow devices no user references. A device is
// deleted only when two consecutive sweeps (an hour apart) both saw it
// orphaned: a pairing saves its device a moment before the user row points at
// it, and a single look would delete a pairing being claimed.
type orphanSweeper struct {
	// seen holds the devices the previous sweep found orphaned.
	seen map[string]struct{}
}

// orphanStore is the part of *store.Store the sweep uses.
type orphanStore interface {
	OrphanDevices(ctx context.Context) ([]string, error)
	DeleteDevice(ctx context.Context, deviceJID string) error
	PurgeUnreferenced(ctx context.Context) error
}

// sweep deletes the devices orphaned in this sweep and the previous one, then
// the whatsmeow rows no remaining device owns or names (store.PurgeUnreferenced):
// that purge runs at every sweep, so rows left by an earlier version or by a
// deletion that failed halfway go even when no device is orphaned. A device
// whose deletion failed stays in the set and is tried again at the next sweep.
func (o *orphanSweeper) sweep(ctx context.Context, st orphanStore) {
	defer func() {
		if err := st.PurgeUnreferenced(ctx); err != nil {
			// Only the type: a database error can quote a row's JID.
			logError(ctx, "jobs: purge unreferenced whatsmeow rows", errors.New(logerr.Type(err)))
		}
	}()

	devices, err := st.OrphanDevices(ctx)
	if err != nil {
		logError(ctx, "jobs: list orphan devices", err)
		return
	}

	now := make(map[string]struct{}, len(devices))
	deleted := 0

	for _, d := range devices {
		if _, was := o.seen[d]; !was {
			now[d] = struct{}{}

			continue
		}

		if err := st.DeleteDevice(ctx, d); err != nil {
			// The device id is a phone number: the error is not logged as is.
			logError(ctx, "jobs: delete orphan device", errors.New(logerr.Type(err)))

			now[d] = struct{}{}

			continue
		}

		deleted++
	}

	o.seen = now

	if deleted > 0 {
		slog.InfoContext(ctx, "jobs: deleted orphan devices", slog.Int("count", deleted))
	}
}

// cleanup deletes the authorization server's expired tokens, sign-ins in
// progress and client assertion ids.
func cleanup(ctx context.Context, auth AuthRows, now func() time.Time) {
	n, err := auth.DeleteExpired(ctx, now())
	if err != nil {
		logError(ctx, "jobs: delete expired rows", err)
		return
	}

	slog.DebugContext(ctx, "jobs: deleted expired rows", slog.Int("count", n))
}

// purge deletes users and clients unused for inactivityWindow, and waitlist
// emails older than waitlistRetention.
func purge(ctx context.Context, st *store.Store, auth AuthRows, ul Unlinker, now func() time.Time) {
	cutoff := now().Add(-inactivityWindow)

	users, err := st.InactiveUsers(ctx, cutoff)
	if err != nil {
		logError(ctx, "jobs: list inactive users", err)
	}

	for _, u := range users {
		if ctx.Err() != nil {
			return
		}

		purgeUser(ctx, st, ul, u.ID, cutoff)
	}

	if n, err := st.PurgeWaitlist(ctx, now().Add(-waitlistRetention)); err != nil {
		logError(ctx, "jobs: purge waitlist", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "jobs: purged waitlist emails", slog.Int("count", n))
	}

	n, err := auth.PurgeUnusedClients(ctx, cutoff, now().Add(-neverUsedClientWindow))
	if err != nil {
		logError(ctx, "jobs: purge unused clients", err)
		return
	}

	if n > 0 {
		slog.InfoContext(ctx, "jobs: purged unused clients", slog.Int("count", n))
	}
}

// purgeUser deletes an inactive user's rows first, then releases their
// WhatsApp device with the device JID the deleted row held. The delete is
// guarded: a user who reconnected since InactiveUsers ran (newer last_seen_at)
// is kept and not unlinked. A failed release only warns: the local data must
// go regardless, the orphan sweep retries the device rows, and the user can
// still remove the device from the phone's linked-devices list.
func purgeUser(ctx context.Context, st *store.Store, ul Unlinker, userID string, cutoff time.Time) {
	deleted, deviceJID, err := st.DeleteUserIfInactive(ctx, userID, cutoff)
	if err != nil {
		logError(ctx, "jobs: delete inactive user", err, slog.String("user_id", userID))
		return
	}

	if !deleted {
		slog.InfoContext(ctx, "jobs: user active again, not purged", slog.String("user_id", userID))
		return
	}

	slog.InfoContext(ctx, "user disconnected", slog.String("user_id", userID), slog.String("reason", reasonInactive))

	if err := ul.Release(ctx, userID, deviceJID); err != nil {
		// Only the error's type: a wrapped whatsmeow error can name the device.
		slog.WarnContext(ctx, "jobs: unlink failed after deleting the user",
			slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))
	}
}

// logError logs a job failure, except the expected one when shutdown
// cancels a job mid-flight.
func logError(ctx context.Context, msg string, err error, attrs ...any) {
	if ctx.Err() != nil {
		return
	}

	slog.ErrorContext(ctx, msg, append(attrs, slog.Any("error", err))...)
}
