package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// GrantEndedFunc is told that a user no longer holds any live token of a
// client: the client was revoked (RFC 7009, or the reuse of a refresh token
// revoked its family), or its last token expired. It runs after the change is
// committed, outside any token transaction, on a context that outlives the
// request, so it may call into the app's own stores. The same pair can be
// reported more than once (a repeated revocation), so it must be idempotent.
// It cannot fail the request that ended the grant: the app logs its own
// errors.
type GrantEndedFunc func(ctx context.Context, userID, clientID string)

// userClient names one user's grants of one client.
type userClient struct{ userID, clientID string }

// endedKey carries an endedGrants in a request's context.
type endedKey struct{}

// endedGrants collects the pairs a request deactivated tokens of, so the
// server can report them once the request's token transaction is over.
type endedGrants struct {
	mu    sync.Mutex
	pairs map[userClient]struct{}
}

// withEndedGrants returns ctx extended with a fresh collector: the revoke and
// reuse paths of fosite record into it through deactivate.
func withEndedGrants(ctx context.Context) (context.Context, *endedGrants) {
	g := &endedGrants{pairs: map[userClient]struct{}{}}

	return context.WithValue(ctx, endedKey{}, g), g
}

// endedGrantsOf returns the collector withEndedGrants put in ctx, nil without one.
func endedGrantsOf(ctx context.Context) *endedGrants {
	g, _ := ctx.Value(endedKey{}).(*endedGrants)

	return g
}

func (g *endedGrants) add(p userClient) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.pairs[p] = struct{}{}
}

// drain returns the collected pairs and empties the collector, so a pair is
// reported once however many times fireEnded runs.
func (g *endedGrants) drain() []userClient {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := make([]userClient, 0, len(g.pairs))
	for p := range g.pairs {
		out = append(out, p)
	}

	clear(g.pairs)

	return out
}

// SetGrantEnded sets the function told when a user's last live token of a
// client is gone; nil, the default, tells nobody. Server construction sets it
// from Config.OnGrantEnded.
func (s *Store) SetGrantEnded(fn GrantEndedFunc) { s.grantEnded = fn }

// noteEnded records, when ctx collects, the pair that owns requestID's
// tokens: deactivate calls it before it marks them inactive.
func (s *Store) noteEnded(ctx context.Context, requestID string) error {
	g := endedGrantsOf(ctx)
	if g == nil || s.grantEnded == nil {
		return nil
	}

	var p userClient

	// One request id belongs to one grant, so one pair; a request without
	// tokens (a code never exchanged) has none.
	err := s.conn(ctx).QueryRowContext(ctx,
		`SELECT user_id, client_id FROM auth_tokens WHERE request_id = ? AND user_id <> '' LIMIT 1`,
		requestID).Scan(&p.userID, &p.clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("mcpauth: note ended grant: %w", err)
	}

	g.add(p)

	return nil
}

// fireEnded tells the hook about every collected pair left without a live
// token. It runs after the request's token work is committed and before the
// answer is written, so the hook's effect is visible to a client that
// proceeds on the answer. A failed
// lookup is logged and skips the pair: a grant never reported is left to the
// app's own purge of inactive users.
func (s *Store) fireEnded(ctx context.Context, g *endedGrants) {
	if g == nil || s.grantEnded == nil {
		return
	}

	// The request may be over already (the client hung up): the hook still runs.
	ctx = context.WithoutCancel(ctx)

	for _, p := range g.drain() {
		s.fireIfEnded(ctx, p)
	}
}

// fireIfEnded calls the hook for p unless p still holds a live token.
func (s *Store) fireIfEnded(ctx context.Context, p userClient) {
	live, err := s.holdsLiveToken(ctx, p.userID, p.clientID)
	if err != nil {
		// Only the pair's presence in logs: ids are the app's, not secrets, but
		// the error text is not needed.
		slog.WarnContext(ctx, "mcpauth: grant end check failed", slog.String("client_id", p.clientID))

		return
	}

	if live {
		return
	}

	s.grantEnded(ctx, p.userID, p.clientID)
}

// holdsLiveToken reports whether userID holds an active, unexpired access or
// refresh token of clientID, as UserClients reads them.
func (s *Store) holdsLiveToken(ctx context.Context, userID, clientID string) (bool, error) {
	// Named conn, not db: see UserClients.
	conn, err := s.outsideTx(ctx)
	if err != nil {
		return false, err
	}

	var live bool

	err = conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM auth_tokens
			WHERE user_id = ? AND client_id = ? AND kind IN (?, ?) AND active = 1 AND expires_at >= ?)`,
		userID, clientID, kindAccess, kindRefresh, s.now().Unix()).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("mcpauth: live token check: %w", err)
	}

	return live, nil
}

// expiringPairs lists the pairs that own a token expiring strictly before
// now: the sweep reports them once the rows are gone.
func (s *Store) expiringPairs(ctx context.Context, conn *sql.DB, now int64) ([]userClient, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT DISTINCT user_id, client_id FROM auth_tokens WHERE expires_at < ? AND user_id <> ''`, now)
	if err != nil {
		return nil, fmt.Errorf("mcpauth: expiring grants: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []userClient

	for rows.Next() {
		var p userClient
		if err := rows.Scan(&p.userID, &p.clientID); err != nil {
			return nil, fmt.Errorf("mcpauth: expiring grants: scan: %w", err)
		}

		out = append(out, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mcpauth: expiring grants: %w", err)
	}

	return out, nil
}
