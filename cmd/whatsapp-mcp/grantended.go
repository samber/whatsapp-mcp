package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

// pairingGrace is how long a client that paired but has not yet exchanged its
// authorization code still counts as connected. A pairing step lives 10
// minutes; the client exchanges its code right after the redirect, so five
// more minutes cover a slow one. Without it, the end of the last other client
// would unlink a phone another client had just paired.
const pairingGrace = 15 * time.Minute

// Results of a client's end, the label values of client_disconnects_total.
const (
	endKept     = "kept"
	endUnlinked = "unlinked"
	endError    = "error"
)

// clientScopes deletes what a user allowed one client; *store.Store in
// production.
type clientScopes interface {
	DeleteClientScopes(ctx context.Context, userID, clientID string) error
}

// clientUnlinker unlinks a user whose last client ended; *wa.Manager in
// production.
type clientUnlinker interface {
	UnlinkIfAbandoned(ctx context.Context, userID, exceptClientID string, grace time.Duration) (wa.UnlinkResult, bool, error)
}

// clientEndMetrics counts what the end of a client did; *obs.Metrics in
// production, nil (nullable) counts nothing.
type clientEndMetrics interface {
	ClientEnded(result string)
}

// clientEnder reacts to an MCP client losing its last token (mcpauth's
// OnGrantEnded): the client's own data goes, and when no other client keeps
// the phone linked, the device is logged out and the user's data deleted.
type clientEnder struct {
	scopes   clientScopes
	unlinker clientUnlinker
	metrics  clientEndMetrics
	log      *slog.Logger
}

// clientEndHook is the OnGrantEnded hook newApp gives the authorization
// server: the one d carries when set, else a clientEnder when d has a store
// and its accounts can unlink an abandoned user (the session manager does),
// else nil (the user stays linked when its clients end).
func clientEndHook(d appDeps) mcpauth.GrantEndedFunc {
	unlinker, ok := d.accounts.(clientUnlinker)
	if d.auth.OnGrantEnded != nil || !ok || d.st == nil {
		return d.auth.OnGrantEnded
	}

	return clientEnder{scopes: d.st, unlinker: unlinker, metrics: d.metrics, log: d.log}.handle
}

// handle runs for every end of a client's grants; it must be idempotent, as
// mcpauth can report one end twice. Errors are logged by type only: a store
// error can quote a JID. A failure leaves the user's data for the inactivity
// purge, which deletes it 180 days after the last use.
func (e clientEnder) handle(ctx context.Context, userID, clientID string) {
	if err := e.scopes.DeleteClientScopes(ctx, userID, clientID); err != nil {
		e.log.WarnContext(ctx, "client disconnected: delete of its scopes failed",
			slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))
	}

	res, unlinked, err := e.unlinker.UnlinkIfAbandoned(ctx, userID, clientID, pairingGrace)

	switch {
	case err != nil:
		e.record(endError)
		e.log.ErrorContext(ctx, "client disconnected: unlink of the abandoned user failed",
			slog.String("user_id", userID), slog.String("error_type", logerr.Type(err)))
	case unlinked:
		e.record(endUnlinked)
		e.log.InfoContext(ctx, "last client disconnected, user unlinked",
			slog.String("user_id", userID), slog.Bool("device_logged_out", res.DeviceLoggedOut || res.AlreadyUnlinked))
	default:
		e.record(endKept)
		e.log.InfoContext(ctx, "client disconnected, another client keeps the user linked",
			slog.String("user_id", userID))
	}
}

func (e clientEnder) record(result string) {
	if e.metrics != nil {
		e.metrics.ClientEnded(result)
	}
}
