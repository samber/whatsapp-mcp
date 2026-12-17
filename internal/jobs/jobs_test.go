package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ory/fosite"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	testKey = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	// waitTimeout bounds every poll and shutdown wait in these tests.
	waitTimeout = 5 * time.Second
	pollEvery   = 10 * time.Millisecond
)

const (
	// deviceSigLen and deviceKeyLen are the byte lengths whatsmeow_device's
	// CHECK constraints require of a signature and a key.
	deviceSigLen = 64
	deviceKeyLen = 32
)

const (
	// testJIDA and testJIDB are the fictional account JIDs of the two users.
	testJIDA = "15555550101@s.whatsapp.net"
	testJIDB = "15555550102@s.whatsapp.net"
)

// TestMain installs libsignal's global logger before any test goroutine
// creates a device: libsignal otherwise sets it lazily, without a lock, on
// the first key signature, and parallel tests creating devices race on it.
func TestMain(m *testing.M) {
	wa.SetupSignalLogger(slog.New(slog.DiscardHandler))

	os.Exit(m.Run())
}

// fakeUnlinker records every user id it is asked to release, with the device
// JID, and answers err.
type fakeUnlinker struct {
	mu      sync.Mutex
	users   []string
	devices map[string]string
	err     error
}

func (f *fakeUnlinker) Release(_ context.Context, userID, deviceJID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.users = append(f.users, userID)

	if f.devices == nil {
		f.devices = make(map[string]string)
	}

	f.devices[userID] = deviceJID

	return f.err
}

func (f *fakeUnlinker) deviceOf(userID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.devices[userID]
}

func (f *fakeUnlinker) unlinked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.users)
}

type fixture struct {
	st   *store.Store
	auth *mcpauth.Store
	ul   *fakeUnlinker
	// a and b are the two stored users.
	a, b store.User
}

func newFixture(t *testing.T, unlinkErr error) *fixture {
	t.Helper()

	ctx := context.Background()

	kr, err := crypto.ParseKeyring(testKey)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data", "db.sqlite"), kr)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	a, err := st.UpsertUser(ctx, testJIDA)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	b, err := st.UpsertUser(ctx, testJIDB)
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	auth := st.AuthStore(nil)
	if err := auth.SaveClient(ctx, &mcpauth.Client{
		ID: "client-1", Source: mcpauth.ClientSourceDCR, Name: "Old", RedirectURIs: []string{"https://app.example.com/cb"},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	return &fixture{st: st, auth: auth, ul: &fakeUnlinker{err: unlinkErr}, a: a, b: b}
}

// inactiveClock is past the purge window for users and clients created now.
func inactiveClock() func() time.Time {
	at := time.Now().Add(inactivityWindow + 24*time.Hour)
	return func() time.Time { return at }
}

// startRun runs Run in the background and returns a stop function that
// cancels it and fails the test if Run does not return.
func startRun(t *testing.T, f *fixture, now func() time.Time) (stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)

		Run(ctx, f.st, f.auth, f.ul, now)
	}()

	return func() {
		cancel()

		select {
		case <-done:
		case <-time.After(waitTimeout):
			t.Fatal("Run did not stop after cancel")
		}
	}
}

// waitDeleted polls until every user is gone.
func waitDeleted(t *testing.T, st *store.Store, users ...store.User) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)

	for {
		remaining := 0

		for _, u := range users {
			_, err := st.UserByJIDOrID(context.Background(), u.ID)
			switch {
			case errors.Is(err, store.ErrNotFound):
			case err != nil:
				t.Fatalf("UserByJIDOrID: %v", err)
			default:
				remaining++
			}
		}

		if remaining == 0 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d users still present", remaining)
		}

		time.Sleep(pollEvery)
	}
}

// waitFor polls cond until it holds, failing the test after waitTimeout.
// Run purges users first, then unlinks their devices, then purges clients:
// stopping the run loop before the last step of interest lets its cancelled
// context abort that step.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(waitTimeout)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(pollEvery)
	}
}

// waitClientGone polls until the client no longer exists.
func waitClientGone(t *testing.T, auth *mcpauth.Store, clientID string) {
	t.Helper()

	waitFor(t, "client "+clientID+" to be purged", func() bool {
		_, err := auth.ClientByID(context.Background(), clientID)

		switch {
		case errors.Is(err, mcpauth.ErrNotFound):
			return true
		case err != nil:
			t.Fatalf("ClientByID: %v", err)
		}

		return false
	})
}

func TestJobs_PurgesInactiveAndUnlinks(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	stop := startRun(t, f, inactiveClock())
	waitDeleted(t, f.st, f.a, f.b)
	waitClientGone(t, f.auth, "client-1")
	waitFor(t, "both unlinks", func() bool { return len(f.ul.unlinked()) >= 2 })
	stop()

	got := f.ul.unlinked()
	slices.Sort(got)

	want := []string{f.a.ID, f.b.ID}
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("unlinked = %q, want exactly %q", got, want)
	}

	if _, err := f.auth.ClientByID(context.Background(), "client-1"); !errors.Is(err, mcpauth.ErrNotFound) {
		t.Errorf("ClientByID after purge: err = %v, want ErrNotFound", err)
	}
}

// TestJobs_PurgePassesDeviceJID: the purge hands the device JID the deleted
// row held to the unlinker, which deletes the whatsmeow device; without it the
// device rows would stay until the orphan sweep.
func TestJobs_PurgePassesDeviceJID(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)

	const device = "15555550101:3@s.whatsapp.net"
	if _, err := f.st.SetDevice(context.Background(), f.a.ID, device); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	stop := startRun(t, f, inactiveClock())
	waitFor(t, "both releases", func() bool { return len(f.ul.unlinked()) >= 2 })
	stop()

	if got := f.ul.deviceOf(f.a.ID); got != device {
		t.Errorf("device JID released for a = %q, want %q", got, device)
	}

	if got := f.ul.deviceOf(f.b.ID); got != "" {
		t.Errorf("device JID released for b = %q, want empty (none linked)", got)
	}
}

func TestJobs_UnlinkFailureStillDeletes(t *testing.T) {
	t.Parallel()

	f := newFixture(t, errors.New("device refused"))
	stop := startRun(t, f, inactiveClock())
	waitDeleted(t, f.st, f.a, f.b)
	waitFor(t, "the unlink calls", func() bool { return len(f.ul.unlinked()) >= 2 })
	stop()

	if got := f.ul.unlinked(); len(got) != 2 {
		t.Errorf("unlink calls = %d, want 2", len(got))
	}
}

func TestJobs_ActiveUsersKept(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	stop := startRun(t, f, time.Now)
	// Run's first pass is synchronous before its loop; give it time, then
	// stop and check nothing was touched.
	time.Sleep(100 * time.Millisecond)
	stop()

	for _, u := range []store.User{f.a, f.b} {
		if _, err := f.st.UserByJIDOrID(context.Background(), u.ID); err != nil {
			t.Errorf("active user %s: %v", u.ID, err)
		}
	}

	if got := f.ul.unlinked(); len(got) != 0 {
		t.Errorf("unlinked = %q, want none", got)
	}

	if _, err := f.auth.ClientByID(context.Background(), "client-1"); err != nil {
		t.Errorf("recent client purged: %v", err)
	}
}

// censusRecorder is an Observer that keeps the last census it received.
type censusRecorder struct {
	mu   sync.Mutex
	last *store.Census
}

func (c *censusRecorder) Census(v store.Census) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.last = &v
}

func (c *censusRecorder) get() *store.Census {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.last
}

func TestJobs_CensusAtStart(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	rec := &censusRecorder{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		Run(ctx, f.st, f.auth, f.ul, time.Now, WithObserver(rec))
	}()

	waitFor(t, "census", func() bool { return rec.get() != nil })
	cancel()
	<-done

	// The fixture holds two users just created (so active) and one DCR
	// client, no live refresh token.
	want := store.Census{Users: 2, ClientsDCR: 1, ActiveHour: 2, ActiveDay: 2}
	if got := *rec.get(); got != want {
		t.Errorf("census = %+v, want %+v", got, want)
	}
}

func TestJobs_StopsOnCancel(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	stop := startRun(t, f, time.Now)
	stop()
}

// TestPurgeUser_ReconnectedMeanwhileKept covers a user listed as inactive who
// reconnects before purgeUser runs: their last_seen_at is now past the cutoff.
func TestPurgeUser_ReconnectedMeanwhileKept(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)

	cutoff := time.Now().Add(-time.Hour)
	for _, u := range []store.User{f.a, f.b} {
		purgeUser(context.Background(), f.st, f.ul, u.ID, cutoff)

		if _, err := f.st.UserByJIDOrID(context.Background(), u.ID); err != nil {
			t.Errorf("reconnected user %s deleted: %v", u.ID, err)
		}
	}

	if got := f.ul.unlinked(); len(got) != 0 {
		t.Errorf("unlinked = %q, want none for a reconnected user", got)
	}
}

// TestPurge_WindowBoundary: with an injected clock, a user last seen exactly
// 180 days ago stays, one second older goes. The cutoff is cut to whole
// seconds, so a clock 1 ns before the exact boundary never purges early.
func TestPurge_WindowBoundary(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)
	seen := f.a.LastSeenAt.Truncate(time.Second)

	present := func() bool {
		_, err := f.st.UserByJIDOrID(ctx, f.a.ID)

		return err == nil
	}

	const day = 24 * time.Hour

	keptAt := map[string]time.Time{
		"180 days minus 1 ns":     seen.Add(180*day - time.Nanosecond),
		"exactly 180 days":        seen.Add(180 * day),
		"180 days plus 1s - 1 ns": seen.Add(180*day + time.Second - time.Nanosecond),
	}

	for name, at := range keptAt {
		purge(ctx, f.st, f.auth, f.ul, func() time.Time { return at })

		if !present() {
			t.Fatalf("%s: user purged", name)
		}
	}

	purge(ctx, f.st, f.auth, f.ul, func() time.Time { return seen.Add(180*day + time.Second) })

	if present() {
		t.Error("180 days plus 1 s: user kept")
	}
}

// grantAuthToken stores an access token the authorization server issued to
// userID, as a signed-in assistant holds.
func grantAuthToken(t *testing.T, auth *mcpauth.Store, userID string) {
	t.Helper()

	req := fosite.NewRequest()
	req.ID = "req-" + userID
	req.Client = &mcpauth.Client{ID: "client-1"}
	req.Session = &fosite.DefaultSession{Subject: userID}

	if err := auth.CreateAccessTokenSession(context.Background(), "sig-"+userID, req); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
}

// hasAuthToken reports whether the access token grantAuthToken stored for
// userID still exists.
func hasAuthToken(t *testing.T, auth *mcpauth.Store, userID string) bool {
	t.Helper()

	_, err := auth.GetAccessTokenSession(context.Background(), "sig-"+userID, new(fosite.DefaultSession))
	switch {
	case err == nil:
		return true
	case errors.Is(err, fosite.ErrNotFound):
		return false
	default:
		t.Fatalf("GetAccessTokenSession: %v", err)
		return false
	}
}

// TestPurge_DeletesAuthRowsOfPurgedUser: the inactivity purge removes the
// tokens the authorization server issued to the purged user with the user,
// and leaves an active user's tokens alone.
func TestPurge_DeletesAuthRowsOfPurgedUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)

	grantAuthToken(t, f.auth, f.a.ID)
	grantAuthToken(t, f.auth, f.b.ID)

	purgeUser(ctx, f.st, f.ul, f.a.ID, time.Now().Add(inactivityWindow))

	if _, err := f.st.UserByJIDOrID(ctx, f.a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("inactive user kept: err = %v, want ErrNotFound", err)
	}

	if hasAuthToken(t, f.auth, f.a.ID) {
		t.Error("purged user's auth token kept")
	}

	if !hasAuthToken(t, f.auth, f.b.ID) {
		t.Error("other user's auth token deleted")
	}
}

// TestCleanup_DeletesExpiredAuthRows: the hourly pass removes the
// authorization server's sign-ins in progress once they expire.
func TestCleanup_DeletesExpiredAuthRows(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)

	if err := f.auth.SavePending(ctx, "pending-1", mcpauth.PendingRecord{Kind: mcpauth.KindMCP, Data: []byte("{}")},
		time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	cleanup(ctx, f.auth, time.Now)

	if _, err := f.auth.TakePending(ctx, "pending-1"); err != nil {
		t.Fatalf("live sign-in deleted: %v", err)
	}

	if err := f.auth.SavePending(ctx, "pending-2", mcpauth.PendingRecord{Kind: mcpauth.KindMCP, Data: []byte("{}")},
		time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	later := func() time.Time { return time.Now().Add(time.Hour) }
	cleanup(ctx, f.auth, later)

	if n, err := f.auth.DeleteExpired(ctx, later()); err != nil || n != 0 {
		t.Errorf("rows left after cleanup = %d, err %v; want 0", n, err)
	}
}

// logBuffer is a bytes.Buffer safe for concurrent writes: the default logger
// is shared with the package's other tests.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// TestPurgeUser_UnlinkFailureLogsUserOnly: an unlink that fails after the
// purge is logged with the app user id, never the account JID.
func TestPurgeUser_UnlinkFailureLogsUserOnly(t *testing.T) {
	t.Parallel()

	f := newFixture(t, errors.New("device refused"))

	// purgeUser logs through the default logger. Other tests of the package
	// may write to the buffer meanwhile; the checks below look for this
	// user's line only.
	var logs logBuffer

	prev, prevOutput, prevFlags := slog.Default(), log.Writer(), log.Flags()

	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	// SetDefault also redirects the log package (output and flags), which
	// restoring the default slog logger leaves as it is.
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	purgeUser(context.Background(), f.st, f.ul, f.a.ID, time.Now().Add(time.Hour))

	var line string

	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, "jobs: unlink failed after deleting the user") && strings.Contains(l, f.a.ID) {
			line = l
		}
	}

	if line == "" {
		t.Fatalf("no unlink warning for user %s in %s", f.a.ID, logs.String())
	}

	if strings.Contains(line, testJIDA) || strings.Contains(line, "15555550101") {
		t.Errorf("unlink warning names the account JID: %q", line)
	}
}

// TestPurge_WaitlistOlderThan365Days: the daily purge removes waitlist emails
// older than 365 days and keeps younger ones.
func TestPurge_WaitlistOlderThan365Days(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)
	now := time.Now()

	const day = 24 * time.Hour

	if err := f.st.AddWaitlist(ctx, "old@example.com", now.Add(-365*day-time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := f.st.AddWaitlist(ctx, "young@example.com", now.Add(-364*day)); err != nil {
		t.Fatal(err)
	}

	purge(ctx, f.st, f.auth, f.ul, func() time.Time { return now })

	if n, err := f.st.PurgeWaitlist(ctx, now.Add(-364*day+time.Second)); err != nil || n != 1 {
		t.Errorf("after the daily purge, %d young rows left (%v), want exactly 1 and the old one gone", n, err)
	}
}

// TestJobs_PurgeDeletesAnchors: the inactivity purge removes the purged user's
// chat anchors with their rows and leaves every other user's anchors.
func TestJobs_PurgeDeletesAnchors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)

	anchor := store.Anchor{ChatJID: "15555550200@s.whatsapp.net", MsgID: "m1", TS: time.Now().Unix()}
	for _, u := range []store.User{f.a, f.b} {
		if _, err := f.st.UpsertAnchors(ctx, u.ID, []store.Anchor{anchor}); err != nil {
			t.Fatalf("UpsertAnchors: %v", err)
		}
	}

	purgeUser(ctx, f.st, f.ul, f.a.ID, time.Now().Add(time.Hour))

	if got, err := f.st.Anchors(ctx, f.a.ID); err != nil || len(got) != 0 {
		t.Errorf("anchors of the purged user = %v, %v; want none", got, err)
	}

	if got, err := f.st.Anchors(ctx, f.b.ID); err != nil || len(got) != 1 {
		t.Errorf("anchors of the other user = %v, %v; want 1", got, err)
	}
}

// newDevice stores a whatsmeow device for deviceJID, referenced by no user.
func newDevice(t *testing.T, st *store.Store, deviceJID string) {
	t.Helper()

	c, err := st.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatalf("WhatsmeowContainer: %v", err)
	}

	jid, err := types.ParseJID(deviceJID)
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}

	dev := c.NewDevice()
	dev.ID = &jid
	// The lengths satisfy whatsmeow_device's CHECK constraints.
	dev.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte("details"),
		AccountSignature:    make([]byte, deviceSigLen),
		AccountSignatureKey: make([]byte, deviceKeyLen),
		DeviceSignature:     make([]byte, deviceSigLen),
	}

	if err := dev.Save(context.Background()); err != nil {
		t.Fatalf("Save device: %v", err)
	}
}

func orphans(t *testing.T, st *store.Store) []string {
	t.Helper()

	got, err := st.OrphanDevices(context.Background())
	if err != nil {
		t.Fatalf("OrphanDevices: %v", err)
	}

	return got
}

// TestJobs_SweepOrphanDevices: a device no user references goes at the second
// sweep that sees it, not the first: a pairing saves its device a moment before
// the user row points at it. A device a user claimed between two sweeps stays.
func TestJobs_SweepOrphanDevices(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)

	const (
		orphan  = "15555550301:1@s.whatsapp.net"
		claimed = "15555550302:1@s.whatsapp.net"
		kept    = "15555550303:1@s.whatsapp.net"
	)

	for _, d := range []string{orphan, claimed, kept} {
		newDevice(t, f.st, d)
	}

	if _, err := f.st.SetDevice(ctx, f.b.ID, kept); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	var sw orphanSweeper

	sw.sweep(ctx, f.st)

	if got := orphans(t, f.st); len(got) != 2 {
		t.Fatalf("after the first sweep orphans = %v, want both still present", got)
	}

	if _, err := f.st.SetDevice(ctx, f.a.ID, claimed); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	sw.sweep(ctx, f.st)

	if got := orphans(t, f.st); len(got) != 0 {
		t.Errorf("after the second sweep orphans = %v, want none", got)
	}

	c, err := f.st.WhatsmeowContainer(nil)
	if err != nil {
		t.Fatal(err)
	}

	devices, err := c.GetAllDevices(ctx)
	if err != nil || len(devices) != 2 {
		t.Errorf("devices left = %d, %v; want the claimed and the kept one", len(devices), err)
	}
}

// TestJobs_RunSweepsOrphansEveryPass: the cleanup pass records the orphans at start and deletes
// them at the next pass.
func TestJobs_RunSweepsOrphansEveryPass(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	newDevice(t, f.st, "15555550304:1@s.whatsapp.net")

	var sw orphanSweeper

	cleanupPass(context.Background(), f.st, f.auth, &sw, time.Now)
	cleanupPass(context.Background(), f.st, f.auth, &sw, time.Now)

	if got := orphans(t, f.st); len(got) != 0 {
		t.Errorf("orphans after two cleanup passes = %v, want none", got)
	}
}

// TestJobs_SweepPurgesLeftovers: every sweep purges the whatsmeow rows no
// device owns, even with no orphan device to delete: rows an earlier version
// left after its deletions disappear at the first sweep.
func TestJobs_SweepPurgesLeftovers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, nil)

	const kept = "15555550305:1@s.whatsapp.net"

	newDevice(t, f.st, kept)

	if _, err := f.st.SetDevice(ctx, f.a.ID, kept); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	tx := func(q string) {
		t.Helper()

		if err := f.st.MaintenanceTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	tx(`INSERT INTO whatsmeow_privacy_tokens (our_jid, their_jid, token, timestamp)
		VALUES ('15555550306:1@s.whatsapp.net', '15555550307@s.whatsapp.net', x'00', 1)`)
	tx(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('900000000307', '15555550307')`)

	var sw orphanSweeper

	sw.sweep(ctx, f.st)

	var tokens, pairs int

	if err := f.st.MaintenanceTx(ctx, func(tx *sql.Tx) error {
		return errors.Join(
			tx.QueryRowContext(ctx, `SELECT count(*) FROM whatsmeow_privacy_tokens`).Scan(&tokens),
			tx.QueryRowContext(ctx, `SELECT count(*) FROM whatsmeow_lid_map`).Scan(&pairs))
	}); err != nil {
		t.Fatalf("count: %v", err)
	}

	if tokens != 0 || pairs != 0 {
		t.Errorf("after one sweep: %d privacy tokens, %d lid pairs; want 0 and 0", tokens, pairs)
	}
}

// TestJobs_SweepPurgeFailureLoggedByType: a failed purge is logged by error
// type only and does not stop the orphan deletion.
//
// Not parallel: it swaps the default logger, which the sweep writes to.
func TestJobs_SweepPurgeFailureLoggedByType(t *testing.T) { //nolint:paralleltest // swaps slog's default logger
	var logs logBuffer

	prev := slog.Default()

	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx := context.Background()
	st := &failingOrphans{device: "15555550778:1@s.whatsapp.net", purgeErr: errors.New("purge failed for 15555550778")}

	var sw orphanSweeper

	sw.sweep(ctx, st)
	sw.sweep(ctx, st)

	if st.purges != 2 || st.deletes != 1 {
		t.Errorf("purges = %d, deletes = %d; want 2 and 1", st.purges, st.deletes)
	}

	if !strings.Contains(logs.String(), "jobs: purge unreferenced whatsmeow rows") {
		t.Fatalf("no failure line in %s", logs.String())
	}

	if strings.Contains(logs.String(), "15555550778") {
		t.Errorf("the failure line quotes the error: %s", logs.String())
	}
}

// failingOrphans lists one orphan device and fails to delete it.
type failingOrphans struct {
	mu       sync.Mutex
	device   string
	deletes  int
	failFor  int
	purges   int
	purgeErr error
}

func (f *failingOrphans) PurgeUnreferenced(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.purges++

	return f.purgeErr
}

func (f *failingOrphans) OrphanDevices(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failFor < 0 {
		return nil, nil
	}

	return []string{f.device}, nil
}

func (f *failingOrphans) DeleteDevice(_ context.Context, jid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.deletes++

	if f.deletes <= f.failFor {
		return errors.New("delete failed for " + jid)
	}

	f.failFor = -1

	return nil
}

// TestJobs_SweepOrphanDevices_DeleteFailureRetried: a failed deletion is logged
// by error type only (the device id holds a phone number), the device is not
// forgotten, and the next sweep tries again.
func TestJobs_SweepOrphanDevices_DeleteFailureRetried(t *testing.T) {
	t.Parallel()

	const device = "15555550777:1@s.whatsapp.net"

	var logs logBuffer

	prev, prevOutput, prevFlags := slog.Default(), log.Writer(), log.Flags()

	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	ctx := context.Background()
	st := &failingOrphans{device: device, failFor: 1}

	var sw orphanSweeper

	sw.sweep(ctx, st) // first sight: recorded, not deleted
	sw.sweep(ctx, st) // second sight: deletion fails

	if st.deletes != 1 {
		t.Fatalf("deletes after two sweeps = %d, want 1", st.deletes)
	}

	var line string

	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, "jobs: delete orphan device") {
			line = l
		}
	}

	if line == "" {
		t.Fatalf("no failure line in %s", logs.String())
	}

	if strings.Contains(line, "15555550777") {
		t.Errorf("the failure line names the device: %q", line)
	}

	sw.sweep(ctx, st) // third sweep: retried, succeeds

	if st.deletes != 2 {
		t.Errorf("deletes after the third sweep = %d, want 2 (retried)", st.deletes)
	}
}
