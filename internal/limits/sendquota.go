package limits

import (
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultGlobalSendsPerHour caps the messages the whole server sends per
	// hour when no quota is configured: every account sends from this server's
	// address, so a mass misuse of many accounts at once stays bounded, while
	// sixteen accounts can still use their full hourly quota (60) at once.
	DefaultGlobalSendsPerHour = 1000
	// DefaultGlobalSendsPerDay is the matching daily cap.
	DefaultGlobalSendsPerDay = 5000
)

const (
	// sendHourWindow and sendDayWindow are the two sliding windows a send quota
	// counts over: an hour catches a burst of batches, a day a slow steady loop.
	sendHourWindow = time.Hour
	sendDayWindow  = 24 * time.Hour
	// sweepEvery is how often a take also drops the keys with no send left in
	// the day window, so the map does not keep every user ever seen.
	sweepEvery = time.Hour
)

// SendQuota caps the messages sent per key over a sliding hour and a sliding
// day. A refused take records nothing. It is safe for concurrent use and holds
// only times, never recipients or text.
type SendQuota struct {
	perHour, perDay int
	now             func() time.Time

	mu        sync.Mutex
	sent      map[string][]time.Time // oldest first, all within the day window
	lastSweep time.Time
}

// NewSendQuota allows perHour sends per sliding hour and perDay per sliding day
// for each key. Both must be positive and perHour at most perDay; anything else
// is a programming error and panics.
func NewSendQuota(perHour, perDay int, now func() time.Time) *SendQuota {
	if perHour <= 0 || perDay <= 0 || perHour > perDay {
		panic(fmt.Sprintf("limits: send quota must be 0 < perHour <= perDay, got %d and %d", perHour, perDay))
	}

	return &SendQuota{perHour: perHour, perDay: perDay, now: now, sent: make(map[string][]time.Time)}
}

// Take records one send for key when both windows have room. When either is
// full it records nothing and returns how long until the oldest send in the
// full window leaves it (the longer wait when both are full).
func (q *SendQuota) Take(key string) (ok bool, retryAfter time.Duration) {
	return TakeAll(QuotaSlot{Quota: q, Key: key})
}

// QuotaSlot names one key of one quota.
type QuotaSlot struct {
	Quota *SendQuota
	Key   string
}

// TakeAll records one send in every slot only when all have room, so a send
// refused by one quota spends nothing in the others. It returns the longest
// wait among the full ones. The quotas must be distinct and every caller must
// pass them in the same order: they are locked in that order.
func TakeAll(slots ...QuotaSlot) (ok bool, retryAfter time.Duration) {
	for _, sl := range slots {
		sl.Quota.mu.Lock()
		defer sl.Quota.mu.Unlock()
	}

	kept := make([][]time.Time, len(slots))

	var wait time.Duration

	for i, sl := range slots {
		var w time.Duration

		kept[i], w = sl.Quota.waitLocked(sl.Key)
		wait = max(wait, w)
	}

	for i, sl := range slots {
		times := kept[i]
		if wait <= 0 {
			times = append(times, sl.Quota.now())
		}

		sl.Quota.sent[sl.Key] = times
	}

	if wait > 0 {
		return false, wait
	}

	return true, 0
}

// waitLocked returns key's sends still in the day window and how long until a
// send fits (0 when one fits now). Caller holds q.mu.
func (q *SendQuota) waitLocked(key string) ([]time.Time, time.Duration) {
	now := q.now()
	q.sweepLocked(now)

	times := pruneBefore(q.sent[key], now.Add(-sendDayWindow))

	var wait time.Duration

	if len(times) >= q.perDay {
		wait = times[len(times)-q.perDay].Add(sendDayWindow).Sub(now)
	}

	if inHour := pruneBefore(times, now.Add(-sendHourWindow)); len(inHour) >= q.perHour {
		wait = max(wait, inHour[len(inHour)-q.perHour].Add(sendHourWindow).Sub(now))
	}

	return times, wait
}

// pruneBefore returns the suffix of times (oldest first) strictly after cutoff.
func pruneBefore(times []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(times) && !times[i].After(cutoff) {
		i++
	}

	return times[i:]
}

// sweepLocked drops, at most once per sweepEvery, the keys whose sends all
// left the day window. Caller holds q.mu.
func (q *SendQuota) sweepLocked(now time.Time) {
	if now.Sub(q.lastSweep) < sweepEvery {
		return
	}

	q.lastSweep = now
	cutoff := now.Add(-sendDayWindow)

	for key, times := range q.sent {
		if len(pruneBefore(times, cutoff)) == 0 {
			delete(q.sent, key)
		}
	}
}

// users is the number of keys held, for tests.
func (q *SendQuota) users() int {
	q.mu.Lock()
	defer q.mu.Unlock()

	return len(q.sent)
}
