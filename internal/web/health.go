package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"github.com/samber/whatsapp-mcp/internal/config"
)

const (
	// pathHealth is the monitoring route. It exists only when a health user
	// and password are configured; otherwise the path is an ordinary 404.
	pathHealth = "/health"

	// healthChallenge names the protection space of the health 401 answer.
	healthChallenge = `Basic realm="health"`

	// healthTimeout bounds one probe. It exceeds the database's 5 s busy
	// timeout, so a locked file answers "locked" before this ends the probe
	// as "timeout".
	healthTimeout = 7 * time.Second

	// healthAllow lists the methods the route serves; HEAD lets a monitor skip the body.
	healthAllow = "GET, HEAD"
)

// Database states of a health answer. They are the only values the body and
// the metric label carry: never an error text, which can quote a path.
const (
	// DatabaseOK means the probe took the write lock and read the schema.
	DatabaseOK = "ok"
	// DatabaseLocked means another writer held the lock past the busy timeout.
	DatabaseLocked = "locked"
	// DatabaseTimeout means the probe did not finish in time (the connection
	// is held in-process, or the volume hangs).
	DatabaseTimeout = "timeout"
	// DatabaseError means any other failure.
	DatabaseError = "error"
)

// ResultUnauthorized is the metric result of a request with wrong or missing
// credentials; every other result is a Database state.
const ResultUnauthorized = "unauthorized"

// HealthCheck probes the database and returns one of the Database states.
type HealthCheck func(ctx context.Context) string

// HealthObserver counts one answered request by result (a Database state or
// ResultUnauthorized); nil drops it.
type HealthObserver func(result string)

// healthBody is the JSON answer. Status is "ok" or "unavailable".
type healthBody struct {
	Status   string `json:"status"`
	Database string `json:"database"`
}

// WithHealth serves GET /health, behind the health user and password, and
// everything else with next. With no health user configured it returns next
// unchanged, so the path is a plain 404. The answer is 200 when the database
// probe passes and 503 with the failing state otherwise.
func WithHealth(cfg config.Config, check HealthCheck, observe HealthObserver, next http.Handler) http.Handler {
	if cfg.HealthUser == "" {
		return next
	}

	if observe == nil {
		observe = func(string) {}
	}

	protected := healthHandler(check, observe)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pathHealth {
			next.ServeHTTP(w, r)
			return
		}

		if !credentialsMatch(r, cfg.HealthUser, cfg.HealthPassword) {
			observe(ResultUnauthorized)
			w.Header().Set("WWW-Authenticate", healthChallenge)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)

			return
		}

		protected.ServeHTTP(w, r)
	})
}

// healthHandler runs the probe for an authenticated request.
func healthHandler(check HealthCheck, observe HealthObserver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", healthAllow)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)

			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()

		state := check(ctx)
		observe(state)

		body := healthBody{Status: "ok", Database: state}
		code := http.StatusOK

		if state != DatabaseOK {
			body.Status = "unavailable"
			code = http.StatusServiceUnavailable
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)

		if r.Method == http.MethodHead {
			return
		}

		// A failed write means the client left: nothing to report to it.
		_ = json.NewEncoder(w).Encode(body)
	})
}

// credentialsMatch reports whether the request carries the Basic credentials.
// Both comparisons always run, so timing does not tell which one failed.
func credentialsMatch(r *http.Request, user, password string) bool {
	gotUser, gotPassword, ok := r.BasicAuth()
	userOK := subtle.ConstantTimeCompare([]byte(gotUser), []byte(user))
	passwordOK := subtle.ConstantTimeCompare([]byte(gotPassword), []byte(password))

	return ok && userOK&passwordOK == 1
}
