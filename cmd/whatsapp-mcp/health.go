package main

import (
	"context"
	"errors"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/web"
)

// healthProbe is what GET /health asks of the store; *store.Store implements it.
type healthProbe interface {
	Health(ctx context.Context) error
}

// healthCheck maps the store's probe onto the database states the health
// endpoint reports. Only the state leaves: an error's text can quote the
// database path.
func healthCheck(probe healthProbe) web.HealthCheck {
	return func(ctx context.Context) string {
		err := probe.Health(ctx)

		switch {
		case err == nil:
			return web.DatabaseOK
		case errors.Is(err, store.ErrLocked):
			return web.DatabaseLocked
		case errors.Is(err, context.DeadlineExceeded):
			return web.DatabaseTimeout
		default:
			return web.DatabaseError
		}
	}
}
