package wa

import (
	"context"
	"errors"
	"sync"
	"time"
)

// PhoneBudget is asked before every request sent to the phone and returns nil
// to allow it, spending one token, or a *ThrottledError to refuse it. The tool
// layer supplies one so that a request budget counts phone requests, not tool
// calls.
type PhoneBudget func() error

// ThrottledError means the request budget refused a phone request. Scope names
// the budget that ran out; it is a fixed label, never data.
type ThrottledError struct {
	RetryAfter time.Duration
	Scope      string
}

func (e *ThrottledError) Error() string { return "wa: request budget spent" }

type budgetKey struct{}

// WithPhoneBudget returns ctx carrying b: every phone request of a call made
// with it asks b first.
func WithPhoneBudget(ctx context.Context, b PhoneBudget) context.Context {
	return context.WithValue(ctx, budgetKey{}, b)
}

// SpendPhoneRequest asks the budget of ctx for one phone request; nil when ctx
// has none.
func SpendPhoneRequest(ctx context.Context) error {
	if b, ok := ctx.Value(budgetKey{}).(PhoneBudget); ok && b != nil {
		return b()
	}

	return nil
}

// callStats counts what one Chats or ReadChat call did to the phone.
type callStats struct {
	mu        sync.Mutex
	sent      int
	throttled bool
}

type statsKey struct{}

// withStats returns ctx carrying fresh stats, and the stats.
func withStats(ctx context.Context) (context.Context, *callStats) {
	st := &callStats{}

	return context.WithValue(ctx, statsKey{}, st), st
}

// statsOf returns the stats of ctx, or nil.
func statsOf(ctx context.Context) *callStats {
	st, _ := ctx.Value(statsKey{}).(*callStats)

	return st
}

func (c *callStats) addSent() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.sent++
}

func (c *callStats) markThrottled() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.throttled = true
}

func (c *callStats) snapshot() (sent int, throttled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.sent, c.throttled
}

// isThrottled reports whether err is a refusal of the request budget.
func isThrottled(err error) bool {
	var th *ThrottledError

	return errors.As(err, &th)
}

// CursorOf returns the before cursor that pages to the messages older than m,
// for a caller that cuts a page and must resume from its oldest kept message.
func CursorOf(m Message) string {
	return encodeCursor(cursor{Chat: m.ChatJID, ID: m.ID, FromMe: m.FromMe, TS: m.Time.Unix()})
}
