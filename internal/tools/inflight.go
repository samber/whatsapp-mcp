package tools

import (
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/samber/whatsapp-mcp/internal/obs"
)

const (
	// retryAfterInFlight is the delay, in seconds, a refused client is told to
	// wait: a tool call ends within seconds, so a slot frees up quickly.
	retryAfterInFlight = 1
	// msgInFlightFull answers a request refused by the cap.
	msgInFlightFull = "server busy, retry later"
)

// limitInFlight lets at most maxInFlight requests run through next at once and
// answers the others 503 with Retry-After. The running count and the refusals
// go to metrics (nil disables them). It counts HTTP requests, not WhatsApp
// sessions: those have their own cap in the session manager. A maxInFlight of
// zero or less disables the cap, but the count stays recorded.
func limitInFlight(maxInFlight int, metrics *obs.Metrics, next http.Handler) http.Handler {
	var running atomic.Int64

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reserve first, then check: two simultaneous requests cannot both
		// slip under the cap.
		n := running.Add(1)
		if maxInFlight > 0 && n > int64(maxInFlight) {
			running.Add(-1)
			metrics.RequestRefused()

			w.Header().Set("Retry-After", strconv.Itoa(retryAfterInFlight))
			http.Error(w, msgInFlightFull, http.StatusServiceUnavailable)

			return
		}

		metrics.RequestStarted()

		defer func() {
			running.Add(-1)
			metrics.RequestFinished()
		}()

		next.ServeHTTP(w, r)
	})
}
