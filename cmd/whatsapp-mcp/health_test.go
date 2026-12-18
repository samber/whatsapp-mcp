package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/obs"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/web"
)

type probeFunc func(context.Context) error

func (f probeFunc) Health(ctx context.Context) error { return f(ctx) }

func TestHealthCheck_MapsStoreErrors(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		err  error
		want string
	}{
		"ok":            {nil, web.DatabaseOK},
		"locked":        {fmt.Errorf("probe: %w", store.ErrLocked), web.DatabaseLocked},
		"timeout":       {fmt.Errorf("probe: %w", context.DeadlineExceeded), web.DatabaseTimeout},
		"other":         {errors.New("disk I/O error"), web.DatabaseError},
		"canceled only": {context.Canceled, web.DatabaseError},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := healthCheck(probeFunc(func(context.Context) error { return tc.err }))(context.Background())
			if got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

// The web package owns the strings and the metrics package lists them: they
// must stay equal, or a state would be dropped from the label set.
func TestHealthStatesMatchMetricLabels(t *testing.T) {
	t.Parallel()

	for _, state := range []string{web.DatabaseOK, web.DatabaseLocked, web.DatabaseTimeout, web.DatabaseError, web.ResultUnauthorized} {
		if !slices.Contains(obs.HealthResults, state) {
			t.Errorf("state %q is missing from obs.HealthResults", state)
		}
	}

	if got, want := len(obs.HealthResults), 5; got != want {
		t.Errorf("obs.HealthResults has %d values, want %d", got, want)
	}
}
