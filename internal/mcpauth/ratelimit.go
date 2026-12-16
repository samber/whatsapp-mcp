package mcpauth

import (
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// minRetryAfter is the smallest wait take reports: Retry-After counts whole
	// seconds and 0 would invite an immediate retry.
	minRetryAfter = time.Second
	// clientCreateRate and clientCreateBurst bound how fast unauthenticated
	// callers can make this server write client rows through registration: a
	// real MCP client registers once per install, so 5 per second with a burst
	// of 20 never slows real use but caps a flood at about 430 000 rows a day,
	// which the never-used purge then removes.
	clientCreateRate  rate.Limit = 5
	clientCreateBurst int        = 20
	// pendingRate and pendingBurst bound how fast unauthenticated callers can
	// make this server write pending sign-in rows. Each real sign-in needs
	// one, so 20 per second with a burst of 100 is far above real load.
	pendingRate  rate.Limit = 20
	pendingBurst int        = 100
	// headerRetryAfter tells a refused caller when to try again.
	headerRetryAfter = "Retry-After"
)

// bucket is a global token bucket shared by every caller.
type bucket struct {
	// mu makes each reserve-then-cancel pair atomic: rate.Limiter's CancelAt
	// only restores a token when no later reservation exists, so two
	// interleaved refusals would leave the bucket in debt.
	mu  sync.Mutex
	lim *rate.Limiter
}

func newBucket(r rate.Limit, burst int) *bucket {
	return &bucket{lim: rate.NewLimiter(r, burst)}
}

// take spends one token at now. When none is available it spends nothing and
// returns how long until one is.
func (b *bucket) take(now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()

	res := b.lim.ReserveN(now, 1)
	if !res.OK() {
		return false, minRetryAfter
	}

	if d := res.DelayFrom(now); d > 0 {
		res.CancelAt(now)

		return false, max(d, minRetryAfter)
	}

	return true, 0
}

// retryWait rounds d up to whole seconds, at least minRetryAfter: the unit
// of Retry-After.
func retryWait(d time.Duration) time.Duration {
	d = max(d, minRetryAfter)
	if rem := d % time.Second; rem != 0 {
		d += time.Second - rem
	}

	return d
}

// retryAfterValue formats d as whole seconds, rounded up, for Retry-After.
func retryAfterValue(d time.Duration) string {
	return strconv.FormatInt(int64(retryWait(d)/time.Second), 10)
}
