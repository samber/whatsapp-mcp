package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/samber/whatsapp-mcp/internal/config"
)

const (
	testHealthUser = "monitor"
	testHealthPass = "0123456789abcdef-health"
	nextBody       = "next-ok"
)

// stubCheck returns a HealthCheck that always reports state and counts calls.
func stubCheck(state string, calls *int) HealthCheck {
	return func(context.Context) string {
		*calls++

		return state
	}
}

func healthConfig(t *testing.T) config.Config {
	t.Helper()

	cfg := testConfig(t)
	cfg.HealthUser = testHealthUser
	cfg.HealthPassword = testHealthPass

	return cfg
}

func healthAuth(r *http.Request) { r.SetBasicAuth(testHealthUser, testHealthPass) }

func TestHealth_OffIsPlain404(t *testing.T) {
	t.Parallel()

	cfg := testConfig(t)
	calls := 0
	h := WithHealth(cfg, stubCheck(DatabaseOK, &calls), nil, New(cfg, newAuth(t, cfg), fixed(mcpBody), fixed(metricsBody)))

	unknown := do(t, h, http.MethodGet, "/no-such-page", nil)
	health := do(t, h, http.MethodGet, pathHealth, healthAuth)
	assertSame404(t, health, unknown)

	if calls != 0 {
		t.Errorf("probe ran %d times with the route off", calls)
	}
}

func TestHealth_BasicAuth(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		user, pass string
		noCreds    bool
	}{
		{name: "no credentials", noCreds: true},
		{name: "wrong password", user: testHealthUser, pass: "wrong-password-123456"},
		{name: "wrong user", user: "someone", pass: testHealthPass},
		{name: "empty", user: "", pass: ""},
		// The metrics credentials must not open the health route.
		{name: "metrics credentials", user: testMetricsUser, pass: testMetricsPass},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				calls    int
				observed []string
			)

			h := WithHealth(healthConfig(t), stubCheck(DatabaseOK, &calls), func(r string) { observed = append(observed, r) }, fixed(nextBody))

			res := do(t, h, http.MethodGet, pathHealth, func(r *http.Request) {
				if !tc.noCreds {
					r.SetBasicAuth(tc.user, tc.pass)
				}
			})
			if res.status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", res.status)
			}

			if got := res.header.Get("WWW-Authenticate"); got != `Basic realm="health"` {
				t.Errorf("WWW-Authenticate = %q", got)
			}

			if calls != 0 {
				t.Errorf("probe ran %d times for an unauthenticated request", calls)
			}

			if !slices.Equal(observed, []string{ResultUnauthorized}) {
				t.Errorf("observed = %v, want [%s]", observed, ResultUnauthorized)
			}
		})
	}
}

func TestHealth_States(t *testing.T) {
	t.Parallel()

	cases := []struct {
		state  string
		status int
		body   string
	}{
		{DatabaseOK, http.StatusOK, `{"status":"ok","database":"ok"}`},
		{DatabaseLocked, http.StatusServiceUnavailable, `{"status":"unavailable","database":"locked"}`},
		{DatabaseTimeout, http.StatusServiceUnavailable, `{"status":"unavailable","database":"timeout"}`},
		{DatabaseError, http.StatusServiceUnavailable, `{"status":"unavailable","database":"error"}`},
	}

	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()

			var (
				calls    int
				observed []string
			)

			h := WithHealth(healthConfig(t), stubCheck(tc.state, &calls), func(r string) { observed = append(observed, r) }, fixed(nextBody))

			res := do(t, h, http.MethodGet, pathHealth, healthAuth)
			if res.status != tc.status {
				t.Fatalf("status = %d, want %d", res.status, tc.status)
			}

			if got := strings.TrimSpace(res.body); got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}

			if !json.Valid([]byte(res.body)) {
				t.Errorf("body is not JSON: %q", res.body)
			}

			if got := res.header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}

			if got := res.header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}

			if !slices.Equal(observed, []string{tc.state}) {
				t.Errorf("observed = %v, want [%s]", observed, tc.state)
			}
		})
	}
}

func TestHealth_MethodsAndPaths(t *testing.T) {
	t.Parallel()

	calls := 0
	h := WithHealth(healthConfig(t), stubCheck(DatabaseOK, &calls), nil, fixed(nextBody))

	head := do(t, h, http.MethodHead, pathHealth, healthAuth)
	if head.status != http.StatusOK || head.body != "" {
		t.Errorf("HEAD: status %d body %q, want 200 and no body", head.status, head.body)
	}

	post := do(t, h, http.MethodPost, pathHealth, healthAuth)
	if post.status != http.StatusMethodNotAllowed || post.header.Get("Allow") != healthAllow {
		t.Errorf("POST: status %d Allow %q, want 405 %q", post.status, post.header.Get("Allow"), healthAllow)
	}

	if calls != 1 {
		t.Errorf("probe ran %d times, want 1 (HEAD only)", calls)
	}

	for _, path := range []string{"/", "/healthz", "/health/", "/mcp"} {
		if res := do(t, h, http.MethodGet, path, nil); res.body != nextBody {
			t.Errorf("GET %s: body %q, want the next handler's", path, res.body)
		}
	}
}

func TestHealth_ReachesHandlerFromNew(t *testing.T) {
	t.Parallel()

	cfg := healthConfig(t)
	calls := 0
	h := WithHealth(cfg, stubCheck(DatabaseOK, &calls), nil, New(cfg, newAuth(t, cfg), fixed(mcpBody), fixed(metricsBody)))

	if res := do(t, h, http.MethodGet, pathHealth, healthAuth); res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.status)
	}

	if res := do(t, h, http.MethodPost, "/mcp", nil); res.body != mcpBody {
		t.Errorf("POST /mcp: body %q, want %q", res.body, mcpBody)
	}
}
