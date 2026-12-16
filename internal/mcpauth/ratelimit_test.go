package mcpauth

import (
	"testing"
	"time"
)

// TestRetryWait pins that a wait is rounded up to whole seconds, at least
// 1 s, and that the Retry-After value counts the same seconds.
func TestRetryWait(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in, want time.Duration
		header   string
	}{
		{0, time.Second, "1"},
		{50 * time.Millisecond, time.Second, "1"},
		{time.Second, time.Second, "1"},
		{time.Second + time.Nanosecond, 2 * time.Second, "2"},
		{2500 * time.Millisecond, 3 * time.Second, "3"},
	} {
		if got := retryWait(tc.in); got != tc.want {
			t.Errorf("retryWait(%v) = %v, want %v", tc.in, got, tc.want)
		}

		if got := retryAfterValue(tc.in); got != tc.header {
			t.Errorf("retryAfterValue(%v) = %q, want %q", tc.in, got, tc.header)
		}
	}
}
