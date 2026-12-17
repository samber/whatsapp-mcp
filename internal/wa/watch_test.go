package wa

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

// activityLog records the ActivityFunc calls of a test.
type activityLog struct {
	mu    sync.Mutex
	calls [][2]string
}

func (a *activityLog) record(userID, chat string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.calls = append(a.calls, [2]string{userID, chat})
}

func (a *activityLog) snapshot() [][2]string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([][2]string(nil), a.calls...)
}

// isDone reports whether w ended, without waiting.
func isDone(w Watch) bool {
	select {
	case <-w.Done():
		return true
	default:
		return false
	}
}

func TestWatch_KeepsSessionPastIdleTimeout(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	w, err := f.m.Watch(context.Background(), userID)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	c := f.lastClient(t)

	f.clock.Advance(10 * testIdle)
	f.m.sweepIdle(context.Background())

	if c.Count(watest.CallDisconnect) != 0 {
		t.Fatalf("watched session disconnected: calls %v", c.Calls())
	}

	w.Close()
	f.m.sweepIdle(context.Background())

	if c.Count(watest.CallDisconnect) != 1 {
		t.Errorf("session of a closed watch not swept as idle: calls %v", c.Calls())
	}
}

// A second watch keeps the session when the first closes.
func TestWatch_SessionStaysWhileAnyWatchOpen(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	first, err := f.m.Watch(context.Background(), userID)
	if err != nil {
		t.Fatalf("first Watch: %v", err)
	}

	second, err := f.m.Watch(context.Background(), userID)
	if err != nil {
		t.Fatalf("second Watch: %v", err)
	}

	first.Close()
	f.clock.Advance(10 * testIdle)
	f.m.sweepIdle(context.Background())

	if c := f.lastClient(t); c.Count(watest.CallDisconnect) != 0 {
		t.Fatalf("session swept with a watch still open: calls %v", c.Calls())
	}

	if got := f.m.ActiveWatches(); got != 1 {
		t.Errorf("ActiveWatches = %d, want 1", got)
	}

	second.Close()

	if got := f.m.ActiveWatches(); got != 0 {
		t.Errorf("ActiveWatches after both closed = %d, want 0", got)
	}
}

func TestWatch_CloseTwiceIsHarmless(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	a, err := f.m.Watch(context.Background(), userID)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	b, err := f.m.Watch(context.Background(), userID)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	a.Close()
	a.Close()

	if got := f.m.ActiveWatches(); got != 1 || isDone(b) {
		t.Errorf("ActiveWatches = %d, other watch done = %v; want 1, false", got, isDone(b))
	}
}

func TestWatch_ActivityForIncomingMessagesOfWatchedUsersOnly(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	watched, _ := f.linkUser(t, "0001")
	other, _ := f.linkUser(t, "0002")

	var log activityLog

	f.m.OnActivity(log.record)

	if _, err := f.m.Watch(context.Background(), watched); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	cw := f.lastClient(t)

	_, co := f.live(t, other)

	co.Emit(liveEvent{Msg: chatMsg("m0", testNowTS, "nobody watches this user")})
	cw.Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "incoming")})

	own := chatMsg("m2", testNowTS+1, "sent by the user")
	own.FromMe = true
	cw.Emit(liveEvent{Msg: own})

	got := log.snapshot()
	if len(got) != 1 || got[0] != [2]string{watched, testChatJID().String()} {
		t.Errorf("activity = %v, want one call for the watched user's chat", got)
	}
}

func TestWatch_ActivityNilFuncIsSafe(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, _ := f.linkUser(t, "0001")

	if _, err := f.m.Watch(context.Background(), userID); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	f.lastClient(t).Emit(liveEvent{Msg: chatMsg("m1", testNowTS, "incoming")})
}

func TestWatch_EndsWithTheSession(t *testing.T) {
	t.Parallel()

	ends := map[string]func(t *testing.T, f *managerFixture, userID string, c *watest.Client){
		"session death": func(_ *testing.T, _ *managerFixture, _ string, c *watest.Client) {
			c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})
		},
		"stream replaced": func(_ *testing.T, _ *managerFixture, _ string, c *watest.Client) {
			c.Emit(streamReplacedEvent{})
		},
		"unlink": func(t *testing.T, f *managerFixture, userID string, _ *watest.Client) {
			t.Helper()

			if _, err := f.m.Unlink(context.Background(), userID); err != nil {
				t.Fatalf("Unlink: %v", err)
			}
		},
		"shutdown": func(t *testing.T, f *managerFixture, _ string, _ *watest.Client) {
			t.Helper()

			if err := f.m.Close(time.Now().Add(time.Second)); err != nil {
				t.Fatalf("Close: %v", err)
			}
		},
	}

	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newManagerFixture(t)
			userID, _ := f.linkUser(t, "0001")
			bystander, _ := f.linkUser(t, "0002")

			w, err := f.m.Watch(context.Background(), userID)
			if err != nil {
				t.Fatalf("Watch: %v", err)
			}

			c := f.lastClient(t)

			wb, err := f.m.Watch(context.Background(), bystander)
			if err != nil {
				t.Fatalf("Watch of the other user: %v", err)
			}

			end(t, f, userID, c)

			if !isDone(w) {
				t.Error("watch still open after the session ended")
			}

			if name != "shutdown" && isDone(wb) {
				t.Error("watch of another user ended")
			}

			if name != "shutdown" && f.m.ActiveWatches() != 1 {
				t.Errorf("ActiveWatches = %d, want the other user's one", f.m.ActiveWatches())
			}

			w.Close() // after the end: harmless
		})
	}
}

func TestWatch_RefusalsLeaveNoWatch(t *testing.T) {
	t.Parallel()

	t.Run("not linked", func(t *testing.T) {
		t.Parallel()

		f := newManagerFixture(t)

		if _, err := f.m.Watch(context.Background(), "no-such-user"); !errors.Is(err, ErrNeedsPairing) {
			t.Fatalf("err = %v, want ErrNeedsPairing", err)
		}

		if got := f.m.ActiveWatches(); got != 0 {
			t.Errorf("ActiveWatches = %d, want 0", got)
		}
	})

	t.Run("cap reached", func(t *testing.T) {
		t.Parallel()

		f := newManagerFixture(t, withMaxLive(1))
		a, _ := f.linkUser(t, "0001")
		b, _ := f.linkUser(t, "0002")

		if _, err := f.m.Watch(context.Background(), a); err != nil {
			t.Fatalf("Watch: %v", err)
		}

		// a is watched, so idle a never makes room for b.
		f.clock.Advance(10 * testIdle)

		if _, err := f.m.Watch(context.Background(), b); !errors.Is(err, ErrSessionCapReached) {
			t.Fatalf("err = %v, want ErrSessionCapReached", err)
		}

		if got := f.m.ActiveWatches(); got != 1 {
			t.Errorf("ActiveWatches = %d, want 1", got)
		}
	})

	t.Run("shutting down", func(t *testing.T) {
		t.Parallel()

		f := newManagerFixture(t)
		userID, _ := f.linkUser(t, "0001")

		if err := f.m.Close(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if _, err := f.m.Watch(context.Background(), userID); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("err = %v, want ErrShuttingDown", err)
		}
	})
}
