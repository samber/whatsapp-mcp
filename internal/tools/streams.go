package tools

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/obs"
)

const (
	// reasonServerCap is the fixed `reason` label of a refusal. It is the only
	// one here: a user's own cap is on subscriptions (maxSubscriptionsPerUser),
	// enforced and logged by openSubscription, so a stream never passes this
	// middleware for it.
	reasonServerCap = obs.StreamServerCap
	// msgStreamsServerFull answers a stream refused by --max-in-flight-streams.
	msgStreamsServerFull = "too many open streams, retry later"
	// codeStreamRefused is a JSON-RPC server error (the -32000 range is
	// reserved for implementation-defined errors).
	codeStreamRefused = -32000
	// logStreamRefused is the message of the line logged for each refusal.
	logStreamRefused = "stream refused"
)

// streamCount counts the open listen streams of the whole server.
type streamCount struct {
	mu    sync.Mutex
	total int
}

// acquire reserves a stream. It returns a release func, or nil when serverCap
// is reached. A serverCap of zero or less disables the cap.
func (c *streamCount) acquire(serverCap int) (release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if serverCap > 0 && c.total >= serverCap {
		return nil
	}

	c.total++

	var once sync.Once

	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()

			c.total--
		})
	}
}

// limitStreams returns a middleware bounding subscriptions/listen calls: at
// most deps.MaxInFlightStreams open in all, each ended after
// deps.MaxStreamLifetime. A zero value disables its bound. Other methods pass
// through untouched.
//
// It runs before any subscription of the stream opens, so a refused stream
// opens no Watch and connects no WhatsApp session. A refusal gets a JSON-RPC
// error and one `stream refused` line holding the reason and the internal user
// id (never a chat id or a URI). An admitted call holds its slot until the
// handler returns, whatever the cause: lifetime, shutdown or client gone; the
// subscriptions of the stream end with its context, which closes their
// Watches. The lifetime ends the call the way shutdown does, by canceling its
// context, so go-sdk answers with its graceful end result.
func limitStreams(deps Deps) mcp.Middleware {
	count := &streamCount{}
	log := deps.logger()

	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodSubscriptionsListen {
				return next(ctx, method, req)
			}

			release := count.acquire(deps.MaxInFlightStreams)
			if release == nil {
				userID, _ := mcpauth.UserID(ctx)

				deps.Metrics.StreamRefused(reasonServerCap)
				// The stream is a refused subscription attempt too; its URIs are
				// unread, so the kind is other.
				deps.Metrics.Subscribed(obs.SubscriptionKindOther, obs.SubscriptionRefused)
				log.LogAttrs(ctx, slog.LevelInfo, logStreamRefused, slog.String("reason", reasonServerCap), slog.String("user_id", userID))

				return nil, &jsonrpc.Error{Code: codeStreamRefused, Message: msgStreamsServerFull}
			}

			deps.Metrics.StreamStarted()

			defer func() {
				release()
				deps.Metrics.StreamFinished()
			}()

			if deps.MaxStreamLifetime > 0 {
				var cancel context.CancelFunc

				ctx, cancel = context.WithCancel(ctx)
				defer cancel()

				timer := time.AfterFunc(deps.MaxStreamLifetime, func() {
					deps.Metrics.StreamExpired()
					cancel()
				})
				defer timer.Stop()
			}

			return next(ctx, method, req)
		}
	}
}
