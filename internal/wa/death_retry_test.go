package wa

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa/watest"
)

// errDeleteBusy is the fake store failure of the retry tests; its text quotes
// a phone number, which no log line may repeat.
var errDeleteBusy = errors.New("database is locked while deleting 15555550001")

// lockedBuffer is a log sink safe for the session goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func withLog(w *lockedBuffer) fixtureOption {
	return func(_ *ManagerConfig, d *ManagerDeps, _ *managerFixture) {
		d.Log = slog.New(slog.NewJSONHandler(w, nil))
	}
}

// flakyDeletes fails the first failFor deletions, then runs the real one, and
// records the backoff waits without sleeping.
type flakyDeletes struct {
	mu       sync.Mutex
	st       *store.Store
	failFor  int
	attempts int
	waits    []time.Duration
}

func (f *flakyDeletes) deleteUser(ctx context.Context, userID string) (string, error) {
	f.mu.Lock()
	f.attempts++
	fail := f.attempts <= f.failFor
	f.mu.Unlock()

	if fail {
		return "", errDeleteBusy
	}

	return f.st.DeleteUser(ctx, userID)
}

func (f *flakyDeletes) after(d time.Duration) <-chan time.Time {
	f.mu.Lock()
	f.waits = append(f.waits, d)
	f.mu.Unlock()

	c := make(chan time.Time, 1)
	c <- time.Time{}

	return c
}

func (f *flakyDeletes) counts() (int, []time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.attempts, append([]time.Duration(nil), f.waits...)
}

func installFlaky(f *managerFixture, failFor int) *flakyDeletes {
	fd := &flakyDeletes{st: f.st, failFor: failFor}
	f.m.deleteUser = fd.deleteUser
	f.m.after = fd.after

	return fd
}

// TestManager_DeathRetriesFailedDelete: a user deletion that fails at session
// death is retried with a growing backoff; once it succeeds the user's rows
// and device are gone.
func TestManager_DeathRetriesFailedDelete(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t)
	userID, dev := f.linkUser(t, "0001")
	fd := installFlaky(f, deathDeleteAttempts-1)
	_, c := f.live(t, userID)

	c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	ctx := context.Background()

	attempts, waits := fd.counts()
	if attempts != deathDeleteAttempts {
		t.Errorf("delete attempts = %d, want %d", attempts, deathDeleteAttempts)
	}

	want := []time.Duration{deathDeleteBackoff, 2 * deathDeleteBackoff}
	if len(waits) != len(want) || waits[0] != want[0] || waits[1] != want[1] {
		t.Errorf("backoff waits = %v, want %v", waits, want)
	}

	if _, err := f.st.Device(ctx, userID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("user row: err = %v, want ErrNotFound", err)
	}

	if d, err := f.wrapped.GetDevice(ctx, dev); err != nil || d != nil {
		t.Errorf("whatsmeow device = %v, %v; want deleted", d, err)
	}

	if got, err := f.m.Status(ctx, userID); err != nil || got != StatusNeedsPairing {
		t.Errorf("Status = %q, %v; want %q", got, err, StatusNeedsPairing)
	}

	if f.m.isDead(userID) {
		t.Error("the dead mark outlived the deletion")
	}
}

// TestManager_DeathDeleteGivesUp: after the last attempt fails, the failure is
// logged by error type only and the rows are left for the next purge; the user
// reads as needing pairing, never as linked, and no reconnection is tried.
func TestManager_DeathDeleteGivesUp(t *testing.T) {
	t.Parallel()

	var logs lockedBuffer

	f := newManagerFixture(t, withLog(&logs), withLogoutWait(testShortWait))
	userID, _ := f.linkUser(t, "0001")
	fd := installFlaky(f, deathDeleteAttempts+1)
	_, c := f.live(t, userID)

	c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	ctx := context.Background()

	if attempts, _ := fd.counts(); attempts != deathDeleteAttempts {
		t.Errorf("delete attempts = %d, want %d (bounded)", attempts, deathDeleteAttempts)
	}

	if got, err := f.st.Device(ctx, userID); err != nil || got == "" {
		t.Fatalf("user row = %q, %v; want it left for the next purge", got, err)
	}

	if got, err := f.m.Status(ctx, userID); err != nil || got != StatusNeedsPairing {
		t.Errorf("Status = %q, %v; want %q after the session died", got, err, StatusNeedsPairing)
	}

	clients := f.clientCount()

	if _, err := f.m.Session(ctx, userID); !errors.Is(err, ErrNeedsPairing) {
		t.Errorf("Session after death: err = %v, want ErrNeedsPairing", err)
	}

	if f.clientCount() != clients {
		t.Error("Session dialed a device whose session died")
	}

	out := logs.String()
	if !strings.Contains(out, "delete user at session death failed") {
		t.Fatalf("no failure line in %s", out)
	}

	if strings.Contains(out, "15555550001") || strings.Contains(out, "database is locked") {
		t.Errorf("a log line quotes the error or the number: %s", out)
	}
}

// TestManager_DeadMarkClearedByPairingAndUnlink: a new pairing lets a dead
// user's calls through again, and Unlink drops the mark with the rows.
func TestManager_DeadMarkClearedByPairingAndUnlink(t *testing.T) {
	t.Parallel()

	f := newManagerFixture(t, withLogoutWait(testShortWait))
	userID, _ := f.linkUser(t, "0001")
	installFlaky(f, deathDeleteAttempts+1)
	_, c := f.live(t, userID)

	c.Emit(loggedOutEvent{Reason: ReasonLoggedOut})

	ctx := context.Background()

	if err := f.m.Adopt(ctx, userID, &watest.Client{}); err != nil {
		t.Fatalf("Adopt: %v", err)
	}

	if _, err := f.m.Session(ctx, userID); err != nil {
		t.Errorf("Session after a new pairing: %v", err)
	}

	f.m.setDead(userID, true)

	if _, err := f.m.Unlink(ctx, userID); err != nil {
		t.Fatalf("Unlink: %v", err)
	}

	if _, err := f.st.Device(ctx, userID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("user row after Unlink: err = %v, want ErrNotFound", err)
	}

	if f.m.isDead(userID) {
		t.Error("Unlink left the dead mark")
	}
}
