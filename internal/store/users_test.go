package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ory/fosite"

	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

// Fixed test keys: 32 bytes each, base64-encoded.
const (
	testKeyA = "A:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	testKeyB = "B:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
)

// testJIDSuffix ends the account JIDs of the test users.
const testJIDSuffix = "@s.whatsapp.net"

// jid is the fictional account JID of test user n.
func jid(n string) string { return "1555555" + n + testJIDSuffix }

func mustKeyring(t *testing.T, s string) *crypto.Keyring {
	t.Helper()

	kr, err := crypto.ParseKeyring(s)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}

	return kr
}

func openAt(t *testing.T, path, keys string) *Store {
	t.Helper()

	s, err := Open(context.Background(), path, mustKeyring(t, keys))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	return s
}

func openTemp(t *testing.T) *Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "nested", "dir", "db.sqlite"), testKeyA)
}

// grantAuthToken stores an access token the authorization server issued to userID.
func grantAuthToken(t *testing.T, s *Store, userID string) {
	t.Helper()

	req := fosite.NewRequest()
	req.ID = "req-" + userID
	req.Client = &mcpauth.Client{ID: "client-1"}
	req.Session = &fosite.DefaultSession{Subject: userID}

	if err := s.AuthStore(nil).CreateAccessTokenSession(context.Background(), "sig-"+userID, req); err != nil {
		t.Fatalf("CreateAccessTokenSession: %v", err)
	}
}

// authTokenCount counts the authorization server's tokens owned by userID.
func authTokenCount(t *testing.T, s *Store, userID string) int {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM auth_tokens WHERE user_id = ?`, userID).Scan(&n); err != nil {
		t.Fatalf("count auth_tokens: %v", err)
	}

	return n
}

func TestOpen_MigratesTwiceIdempotent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sub", "db.sqlite")
	kr := mustKeyring(t, testKeyA)

	s1, err := Open(ctx, path, kr)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}

	if _, err := s1.UpsertUser(ctx, jid("1001")); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2 := openAt(t, path, testKeyA)

	var n int
	if err := s2.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatalf("count migrations: %v", err)
	}

	// Reopening applies nothing twice: one row per embedded migration file,
	// the app's and the authorization server's.
	files, err := fs.ReadDir(migrationsFS, migrationsDir)
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}

	authFiles, err := fs.Glob(mcpauth.Migrations(), authMigrationGlob)
	if err != nil {
		t.Fatalf("list auth migrations: %v", err)
	}

	if want := len(files) + len(authFiles); n != want {
		t.Errorf("schema_migrations rows = %d, want %d", n, want)
	}

	if _, err := s2.UserByJIDOrID(ctx, jid("1001")); err != nil {
		t.Errorf("user lost after reopen: %v", err)
	}

	var fk int
	if err := s2.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("pragma foreign_keys: %v", err)
	}

	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}

	var mode string
	if err := s2.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	// WAL needs shared memory, which network filesystems do not provide.
	if mode != "delete" {
		t.Errorf("journal_mode = %q, want delete", mode)
	}
}

func TestOpen_RejectsQueryInPath(t *testing.T) {
	t.Parallel()

	_, err := Open(context.Background(), filepath.Join(t.TempDir(), "db?x=1"), mustKeyring(t, testKeyA))
	if err == nil {
		t.Fatal("Open accepted a path with '?'")
	}
}

// TestOpen_RejectsUnknownMigration: a database that records a migration this
// binary lacks (a newer build wrote it) fails without telling the operator to
// delete it, and keeps what it recorded.
func TestOpen_RejectsUnknownMigration(t *testing.T) {
	t.Parallel()

	const newerMigration = "999_from_a_newer_build.sql"

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data", "db.sqlite")

	s, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 1)`, newerMigration); err != nil {
		t.Fatalf("record migration: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err = Open(ctx, path, mustKeyring(t, testKeyA))
	if !errors.Is(err, ErrUnknownMigration) {
		t.Fatalf("err = %v, want ErrUnknownMigration", err)
	}

	if msg := err.Error(); !strings.Contains(msg, path) || !strings.Contains(msg, newerMigration) || strings.Contains(msg, "delete") {
		t.Errorf("message %q must name %s and %s and never say delete", msg, path, newerMigration)
	}

	raw, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	t.Cleanup(func() {
		if err := raw.Close(); err != nil {
			t.Errorf("close raw: %v", err)
		}
	})

	var n int
	if err := raw.QueryRowContext(ctx,
		`SELECT count(*) FROM schema_migrations WHERE version = ?`, newerMigration).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}

	if n != 1 {
		t.Errorf("refused database lost its record of %s", newerMigration)
	}
}

func TestUpsertUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u1, err := s.UpsertUser(ctx, " "+jid("1001")+" ")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if len(u1.ID) != 2*userIDBytes {
		t.Errorf("ID = %q, want %d hex chars", u1.ID, 2*userIDBytes)
	}

	if u1.WAJID != jid("1001") || u1.DeviceJID != "" {
		t.Errorf("WAJID = %q, DeviceJID = %q; want the trimmed JID and no device", u1.WAJID, u1.DeviceJID)
	}

	// The same account pairs again: same row, same id, later last_seen_at.
	s.now = func() time.Time { return u1.LastSeenAt.Add(time.Hour) }

	u2, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser again: %v", err)
	}

	if u2.ID != u1.ID || !u2.CreatedAt.Equal(u1.CreatedAt) {
		t.Errorf("second upsert = %+v, want the same user and creation date as %+v", u2, u1)
	}

	if !u2.LastSeenAt.After(u1.LastSeenAt) {
		t.Errorf("LastSeenAt = %v, want after %v", u2.LastSeenAt, u1.LastSeenAt)
	}

	other, err := s.UpsertUser(ctx, jid("1002"))
	if err != nil {
		t.Fatalf("UpsertUser other: %v", err)
	}

	if other.ID == u1.ID {
		t.Error("two JIDs share one user id")
	}
}

func TestUpsertUser_RejectsEmptyJID(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	for _, in := range []string{"", "  ", "\t\n"} {
		if _, err := s.UpsertUser(context.Background(), in); err == nil {
			t.Errorf("UpsertUser(%q) accepted an empty JID", in)
		}
	}
}

func TestUserByJIDOrID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	number := strings.TrimSuffix(jid("1001"), testJIDSuffix)

	for _, q := range []string{u.ID, " " + u.ID + " ", jid("1001"), number, e164Prefix + number, " " + e164Prefix + number + " "} {
		got, err := s.UserByJIDOrID(ctx, q)
		if err != nil {
			t.Errorf("UserByJIDOrID(%q): %v", q, err)
			continue
		}

		if got.ID != u.ID {
			t.Errorf("UserByJIDOrID(%q).ID = %q, want %q", q, got.ID, u.ID)
		}
	}

	// Near misses: another number, a prefix and a suffix of the number, an
	// empty query, and a JID of another server.
	for _, q := range []string{jid("1002"), number[1:], number + "0", "", "   ", number + "@other.example", "nobody"} {
		if _, err := s.UserByJIDOrID(ctx, q); !errors.Is(err, ErrNotFound) {
			t.Errorf("UserByJIDOrID(%q) err = %v, want ErrNotFound", q, err)
		}
	}
}

func TestDeleteUser_Cascades(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	keep, err := s.UpsertUser(ctx, jid("1002"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	for _, id := range []string{u.ID, keep.ID} {
		grantAuthToken(t, s, id)
	}

	if _, err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if n := authTokenCount(t, s, u.ID); n != 0 {
		t.Errorf("auth_tokens rows left = %d", n)
	}

	if n := authTokenCount(t, s, keep.ID); n != 1 {
		t.Errorf("other user's auth_tokens rows = %d, want 1", n)
	}

	if _, err := s.UserByJIDOrID(ctx, jid("1001")); !errors.Is(err, ErrNotFound) {
		t.Errorf("user still found: %v", err)
	}

	if _, err := s.UserByJIDOrID(ctx, jid("1002")); err != nil {
		t.Errorf("other user lost: %v", err)
	}

	if _, err := s.DeleteUser(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteUser err = %v, want ErrNotFound", err)
	}
}

// TestDeleteUser_RemovesAuthRows: every user deletion (operator disconnect,
// inactivity purge) removes the tokens the authorization
// server issued to that user, and only theirs.
func TestDeleteUser_RemovesAuthRows(t *testing.T) {
	t.Parallel()

	deletions := map[string]func(ctx context.Context, s *Store, userID string) error{
		"DeleteUser": func(ctx context.Context, s *Store, userID string) error {
			_, err := s.DeleteUser(ctx, userID)

			return err
		},
		"DeleteUserIfInactive": func(ctx context.Context, s *Store, userID string) error {
			cutoff := s.now().Add(time.Hour)
			if ok, _, err := s.DeleteUserIfInactive(ctx, userID, cutoff); err != nil || !ok {
				return fmt.Errorf("deleted %v, err %w", ok, err)
			}

			return nil
		},
	}

	for name, del := range deletions {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			s := openTemp(t)

			u, err := s.UpsertUser(ctx, jid("1001"))
			if err != nil {
				t.Fatalf("UpsertUser: %v", err)
			}

			keep, err := s.UpsertUser(ctx, jid("1002"))
			if err != nil {
				t.Fatalf("UpsertUser: %v", err)
			}

			for _, id := range []string{u.ID, keep.ID} {
				grantAuthToken(t, s, id)
			}

			if err := del(ctx, s, u.ID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			if n := authTokenCount(t, s, u.ID); n != 0 {
				t.Errorf("auth_tokens rows of the deleted user = %d, want 0", n)
			}

			if n := authTokenCount(t, s, keep.ID); n != 1 {
				t.Errorf("auth_tokens rows of the other user = %d, want 1", n)
			}
		})
	}
}

func TestInactiveUsers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	base := time.Unix(1_800_000_000, 0)

	s.now = func() time.Time { return base }

	old, err := s.UpsertUser(ctx, jid("2001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	touched, err := s.UpsertUser(ctx, jid("2002"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	s.now = func() time.Time { return base.Add(2 * time.Hour) }
	if _, err := s.UpsertUser(ctx, jid("2003")); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := s.TouchUser(ctx, touched.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	if err := s.FlushTouches(ctx); err != nil {
		t.Fatalf("FlushTouches: %v", err)
	}

	got, err := s.InactiveUsers(ctx, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("InactiveUsers: %v", err)
	}

	if len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("InactiveUsers = %+v, want only %q", got, old.ID)
	}

	if !got[0].LastSeenAt.Equal(base) || got[0].WAJID != jid("2001") {
		t.Errorf("InactiveUsers[0] = %+v", got[0])
	}
	// The cutoff is exclusive: a user seen exactly at `before` is still active.
	if got, err := s.InactiveUsers(ctx, base); err != nil || len(got) != 0 {
		t.Errorf("InactiveUsers(base) = %+v, %v; want none", got, err)
	}
}

// touchFixture opens a store whose clock the test moves with at.
type touchFixture struct {
	s    *Store
	base time.Time
	now  time.Time
}

func newTouchFixture(t *testing.T) *touchFixture {
	t.Helper()
	f := &touchFixture{s: openTemp(t), base: time.Unix(1_800_000_000, 0)}
	f.at(0)

	return f
}

// at moves the store clock to base+d.
func (f *touchFixture) at(d time.Duration) {
	f.now = f.base.Add(d)
	f.s.now = func() time.Time { return f.now }
}

func (f *touchFixture) lastSeen(t *testing.T, number string) time.Time {
	t.Helper()

	got, err := f.s.UserByJIDOrID(context.Background(), jid(number))
	if err != nil {
		t.Fatalf("UserByJIDOrID: %v", err)
	}

	return got.LastSeenAt
}

func TestTouchUser_WritesOnlyOnFlush(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newTouchFixture(t)

	u, err := f.s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	// Touches arrive out of order: the latest time wins, none reaches the database.
	for _, d := range []time.Duration{10 * time.Second, 70 * time.Second, 30 * time.Second} {
		f.at(d)

		if err := f.s.TouchUser(ctx, u.ID); err != nil {
			t.Fatalf("TouchUser: %v", err)
		}
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base) {
		t.Errorf("before flush: last_seen_at = %v, want unchanged %v", got, f.base)
	}

	if err := f.s.FlushTouches(ctx); err != nil {
		t.Fatalf("FlushTouches: %v", err)
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base.Add(70 * time.Second)) {
		t.Errorf("after flush: last_seen_at = %v, want base+70s", got)
	}

	// A flushed time is not written again: overwrite the row, flush with
	// nothing pending, and the overwrite must survive.
	if _, err := f.s.db.ExecContext(ctx, `UPDATE users SET last_seen_at = ? WHERE id = ?`,
		f.base.Add(5*time.Second).Unix(), u.ID); err != nil {
		t.Fatalf("overwrite last_seen_at: %v", err)
	}

	if err := f.s.FlushTouches(ctx); err != nil {
		t.Fatalf("second FlushTouches: %v", err)
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base.Add(5 * time.Second)) {
		t.Errorf("empty flush wrote: last_seen_at = %v, want base+5s", got)
	}
}

func TestFlushTouches_NeverMovesLastSeenBackwards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newTouchFixture(t)
	f.at(10 * time.Second)

	u, err := f.s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	// The touch is older than the row: a reconnect rewrote last_seen_at after it.
	f.at(5 * time.Second)

	if err := f.s.TouchUser(ctx, u.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	if err := f.s.FlushTouches(ctx); err != nil {
		t.Fatalf("FlushTouches: %v", err)
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base.Add(10 * time.Second)) {
		t.Errorf("last_seen_at = %v, want base+10s", got)
	}
}

func TestFlushTouches_FailureKeepsTouchesPending(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newTouchFixture(t)

	u, err := f.s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	f.at(10 * time.Second)

	if err := f.s.TouchUser(ctx, u.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	if err := f.s.FlushTouches(cancelled); err == nil {
		t.Fatal("FlushTouches with a cancelled context succeeded")
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base) {
		t.Fatalf("failed flush wrote: last_seen_at = %v", got)
	}

	// No new touch since: the retry alone must write the time the failed flush took.
	if err := f.s.FlushTouches(ctx); err != nil {
		t.Fatalf("retry FlushTouches: %v", err)
	}

	if got := f.lastSeen(t, "1001"); !got.Equal(f.base.Add(10 * time.Second)) {
		t.Errorf("after retry: last_seen_at = %v, want base+10s", got)
	}
}

func TestFlushTouches_RestoreKeepsNewerTouch(t *testing.T) {
	t.Parallel()

	f := newTouchFixture(t)
	id := "user-1"
	f.s.pendingTouches[id] = f.base.Add(20 * time.Second)

	f.s.restoreTouches(map[string]time.Time{id: f.base.Add(10 * time.Second)})

	if got := f.s.pendingTouches[id]; !got.Equal(f.base.Add(20 * time.Second)) {
		t.Errorf("older restored touch replaced a newer one: %v", got)
	}

	f.s.restoreTouches(map[string]time.Time{id: f.base.Add(30 * time.Second)})

	if got := f.s.pendingTouches[id]; !got.Equal(f.base.Add(30 * time.Second)) {
		t.Errorf("newer restored touch was dropped: %v", got)
	}
}

func TestDeleteUser_DropsPendingTouch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newTouchFixture(t)

	u, err := f.s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := f.s.TouchUser(ctx, u.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	if _, err := f.s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if n := len(f.s.pendingTouches); n != 0 {
		t.Errorf("%d pending touches after DeleteUser, want 0", n)
	}

	if err := f.s.FlushTouches(ctx); err != nil {
		t.Errorf("FlushTouches: %v", err)
	}
}

func TestDeleteUserIfInactive_PendingTouchKeepsUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newTouchFixture(t)

	idle, err := f.s.UpsertUser(ctx, jid("3001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	active, err := f.s.UpsertUser(ctx, jid("3002"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	// Both rows were last seen at base; only "active" called a tool since, and
	// that touch has not been flushed yet.
	cutoff := f.base.Add(time.Hour)
	f.at(2 * time.Hour)

	if err := f.s.TouchUser(ctx, active.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	if deleted, _, err := f.s.DeleteUserIfInactive(ctx, active.ID, cutoff); err != nil || deleted {
		t.Errorf("user with a pending touch: deleted %v, err %v; want false, nil", deleted, err)
	}

	if deleted, _, err := f.s.DeleteUserIfInactive(ctx, idle.ID, cutoff); err != nil || !deleted {
		t.Errorf("idle user: deleted %v, err %v; want true, nil", deleted, err)
	}

	// Once flushed, the database row alone keeps the user.
	if err := f.s.FlushTouches(ctx); err != nil {
		t.Fatalf("FlushTouches: %v", err)
	}

	if deleted, _, err := f.s.DeleteUserIfInactive(ctx, active.ID, cutoff); err != nil || deleted {
		t.Errorf("flushed user: deleted %v, err %v; want false, nil", deleted, err)
	}
}

func TestClose_FlushesPendingTouches(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data", "db.sqlite")

	s, err := Open(ctx, path, mustKeyring(t, testKeyA))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	base := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return base }

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	s.now = func() time.Time { return base.Add(10 * time.Second) }
	if err := s.TouchUser(ctx, u.ID); err != nil {
		t.Fatalf("TouchUser: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got, err := openAt(t, path, testKeyA).UserByJIDOrID(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UserByJIDOrID: %v", err)
	}

	if !got.LastSeenAt.Equal(base.Add(10 * time.Second)) {
		t.Errorf("last_seen_at after Close = %v, want base+10s", got.LastSeenAt)
	}
}

// TestTouchUser_ConcurrentWithFlush is meant for -race: touches race a flusher
// and every touched user must end up written.
func TestTouchUser_ConcurrentWithFlush(t *testing.T) {
	t.Parallel()

	const (
		touchers      = 8
		touchesEach   = 200
		flushes       = 20
		distinctUsers = 4
		// firstNumber offsets the fake numbers away from 0 so none is empty-looking.
		firstNumber = 4000
	)

	ctx := context.Background()
	s := openTemp(t)
	start := time.Now()

	ids := make([]string, distinctUsers)
	for i := range ids {
		u, err := s.UpsertUser(ctx, jid(strconv.Itoa(firstNumber+i)))
		if err != nil {
			t.Fatalf("UpsertUser: %v", err)
		}

		ids[i] = u.ID
		// Reset to the past so only a flushed touch can move the row forward.
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET last_seen_at = 0 WHERE id = ?`, u.ID); err != nil {
			t.Fatalf("reset last_seen_at: %v", err)
		}
	}

	var wg sync.WaitGroup
	for g := range touchers {
		wg.Go(func() {
			for i := range touchesEach {
				if err := s.TouchUser(ctx, ids[(g+i)%distinctUsers]); err != nil {
					t.Errorf("TouchUser: %v", err)
					return
				}
			}
		})
	}

	wg.Go(func() {
		for range flushes {
			if err := s.FlushTouches(ctx); err != nil {
				t.Errorf("FlushTouches: %v", err)
				return
			}
		}
	})
	wg.Wait()

	if err := s.FlushTouches(ctx); err != nil {
		t.Fatalf("final FlushTouches: %v", err)
	}

	for i := range ids {
		got, err := s.UserByJIDOrID(ctx, jid(strconv.Itoa(firstNumber+i)))
		if err != nil {
			t.Fatalf("UserByJIDOrID: %v", err)
		}

		if got.LastSeenAt.Unix() < start.Unix() {
			t.Errorf("user %d: last_seen_at = %v, want at or after %v", i, got.LastSeenAt, start)
		}
	}
}

func TestDeleteUserIfInactive(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	base := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return base }

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	cutoff := base.Add(time.Hour)

	// Seen exactly at the cutoff: the cutoff is exclusive, so the user stays.
	if ok, _, err := s.DeleteUserIfInactive(ctx, u.ID, base); err != nil || ok {
		t.Fatalf("last seen at cutoff: deleted %v, err %v; want false, nil", ok, err)
	}

	// Seen after the cutoff: a reconnect since the list was read.
	if ok, _, err := s.DeleteUserIfInactive(ctx, u.ID, base.Add(-time.Hour)); err != nil || ok {
		t.Fatalf("seen after cutoff: deleted %v, err %v; want false, nil", ok, err)
	}

	if _, err := s.UserByJIDOrID(ctx, jid("1001")); err != nil {
		t.Fatalf("user gone after refused deletes: %v", err)
	}

	grantAuthToken(t, s, u.ID)

	if ok, _, err := s.DeleteUserIfInactive(ctx, u.ID, cutoff); err != nil || !ok {
		t.Fatalf("still inactive: deleted %v, err %v; want true, nil", ok, err)
	}

	if n := authTokenCount(t, s, u.ID); n != 0 {
		t.Errorf("auth_tokens left = %d", n)
	}

	if ok, _, err := s.DeleteUserIfInactive(ctx, u.ID, cutoff); err != nil || ok {
		t.Errorf("missing user: deleted %v, err %v; want false, nil", ok, err)
	}
}

// TestAccountJID returns the paired account JID by our user id only: a JID
// or a number passed as the id finds nothing.
func TestAccountJID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)

	u, err := s.UpsertUser(ctx, jid("1001"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	got, err := s.AccountJID(ctx, u.ID)
	if err != nil || got != jid("1001") {
		t.Fatalf("AccountJID(id) = %q, %v; want %q", got, err, jid("1001"))
	}

	number := strings.TrimSuffix(jid("1001"), testJIDSuffix)

	for _, q := range []string{"", jid("1001"), number, e164Prefix + number, "nobody"} {
		if got, err := s.AccountJID(ctx, q); !errors.Is(err, ErrNotFound) {
			t.Errorf("AccountJID(%q) = %q, %v; want ErrNotFound", q, got, err)
		}
	}
}
