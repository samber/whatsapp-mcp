package mcpauth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ory/fosite"
	"github.com/ory/fosite/storage"
	_ "modernc.org/sqlite"
)

const (
	// testDSNPragmas mirror the app's database: enforced foreign keys and a
	// single connection, so the tests exercise the same locking.
	testDSNPragmas = "?_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_txlock=immediate"
	testClientA    = "https://a.example.com/client.json"
	testClientB    = "https://b.example.com/client.json"
	testScope      = "contacts"
)

// testNow is a fixed clock so expiry assertions are exact.
var testNow = time.Unix(1_900_000_000, 0)

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func openTestStore(t *testing.T) (*Store, *sql.DB, *testClock) {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "auth.db")+testDSNPragmas)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	clock := &testClock{t: testNow}
	s := OpenStore(db, clock.now)
	s.SetScope(testScope)

	return s, db, clock
}

func saveClient(t *testing.T, s *Store, id string) {
	t.Helper()

	if err := s.SaveClient(context.Background(), &Client{
		ID: id, Source: ClientSourceCIMD, Name: "c", RedirectURIs: []string{"https://x.example.com/cb"},
	}); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}
}

func newRequest(reqID, clientID, subject string) *fosite.Request {
	sess := &fosite.DefaultSession{Subject: subject}
	sess.SetExpiresAt(fosite.AuthorizeCode, testNow.Add(10*time.Minute))
	sess.SetExpiresAt(fosite.AccessToken, testNow.Add(time.Hour))
	sess.SetExpiresAt(fosite.RefreshToken, testNow.Add(24*time.Hour))

	r := fosite.NewRequest()
	r.ID = reqID
	r.RequestedAt = testNow
	r.Client = &Client{ID: clientID}
	r.Session = sess

	return r
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()

	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}

	return n
}

func TestStore_MigrationsNamespaced(t *testing.T) {
	t.Parallel()

	files := 0

	err := fs.WalkDir(Migrations(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		files++

		if !strings.HasPrefix(name, "mcpauth/") {
			t.Errorf("migration %q is not under mcpauth/", name)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if files == 0 {
		t.Fatal("no migration files")
	}
}

func TestMigrate_RecordsVersionsAndIsIdempotent(t *testing.T) {
	t.Parallel()

	_, db, _ := openTestStore(t)

	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	if n := count(t, db, `SELECT count(*) FROM schema_migrations WHERE version = 'mcpauth/001_init.sql'`); n != 1 {
		t.Fatalf("recorded versions = %d, want 1", n)
	}
}

func TestStore_JTIScopedPerClient(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	exp := clock.t.Add(5 * time.Minute)
	ctxA := WithAssertionClient(context.Background(), testClientA)
	ctxB := WithAssertionClient(context.Background(), testClientB)

	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); err != nil {
			t.Fatalf("fresh jti refused: %v", err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", exp); err != nil {
			t.Fatalf("first use refused: %v", err)
		}
	}

	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); !errors.Is(err, fosite.ErrJTIKnown) {
			t.Fatalf("replay check = %v, want ErrJTIKnown", err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", exp); !errors.Is(err, fosite.ErrJTIKnown) {
			t.Fatalf("replay = %v, want ErrJTIKnown", err)
		}
	}
}

// TestStore_JTIRefusesMissingClient checks that a jti never lands in a
// namespace shared by every client: without WithAssertionClient both calls
// fail, and neither reads as a replay.
func TestStore_JTIRefusesMissingClient(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)

	for name, ctx := range map[string]context.Context{
		"untagged": context.Background(),
		"empty id": WithAssertionClient(context.Background(), ""),
	} {
		if err := s.ClientAssertionJWTValid(ctx, "jti-1"); err == nil || errors.Is(err, fosite.ErrJTIKnown) {
			t.Errorf("%s: ClientAssertionJWTValid = %v, want a non-replay error", name, err)
		}

		if err := s.SetClientAssertionJWT(ctx, "jti-1", clock.t.Add(time.Minute)); err == nil || errors.Is(err, fosite.ErrJTIKnown) {
			t.Errorf("%s: SetClientAssertionJWT = %v, want a non-replay error", name, err)
		}
	}

	if n := count(t, db, `SELECT count(*) FROM auth_assertion_jtis`); n != 0 {
		t.Fatalf("stored jti rows = %d, want 0", n)
	}
}

func TestStore_JTIHashedAtRest(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := WithAssertionClient(context.Background(), testClientA)

	if err := s.SetClientAssertionJWT(ctx, "secret-jti", clock.t.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_assertion_jtis WHERE length(jti_hash) = 32 AND instr(jti_hash, 'secret-jti') = 0`); n != 1 {
		t.Fatalf("hashed rows = %d, want 1", n)
	}
}

func TestStore_JTIExpiredCanRecur(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := WithAssertionClient(context.Background(), testClientA)

	if err := s.SetClientAssertionJWT(ctx, "j", clock.t.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	clock.t = clock.t.Add(2 * time.Minute)

	if err := s.SetClientAssertionJWT(ctx, "j", clock.t.Add(time.Minute)); err != nil {
		t.Fatalf("recurring expired jti refused: %v", err)
	}

	if err := s.SetClientAssertionJWT(ctx, "far", clock.t.Add(2*time.Hour)); err == nil {
		t.Fatal("far-future exp accepted")
	}

	if err := s.SetClientAssertionJWT(ctx, "", clock.t.Add(time.Minute)); err == nil {
		t.Fatal("empty jti accepted")
	}
}

func TestStore_DeleteCachedDocumentKeepsTokens(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "sig-r", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatalf("create refresh: %v", err)
	}

	if err := s.CreateAccessTokenSession(ctx, "sig-a", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatalf("create access: %v", err)
	}

	if err := s.DeleteCachedDocument(ctx, testClientA); err != nil {
		t.Fatalf("DeleteCachedDocument: %v", err)
	}

	if _, err := s.ClientByID(ctx, testClientA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("client after delete = %v, want ErrNotFound", err)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE client_id = ?`, testClientA); n != 2 {
		t.Fatalf("tokens after DeleteCachedDocument = %d, want 2", n)
	}
}

func TestStore_ClientRoundTrip(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	in := &Client{
		ID: testClientA, Source: ClientSourceCIMD, Name: "Named", RedirectURIs: []string{"https://x.example.com/cb"},
		AuthMethod: AuthMethodPrivateKeyJWT, SigningAlg: "ES256", JWKSURI: "https://a.example.com/jwks",
		ExpiresAt: testNow.Add(time.Hour),
	}
	if err := s.SaveClient(ctx, in); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	got, err := s.ClientByID(ctx, testClientA)
	if err != nil {
		t.Fatalf("ClientByID: %v", err)
	}

	if got.IsPublic() || got.SigningAlg != "ES256" || got.JWKSURI != in.JWKSURI || got.Name != "Named" ||
		!got.ExpiresAt.Equal(in.ExpiresAt) || got.GetScopes()[0] != testScope {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	if err := s.SaveClient(ctx, &Client{ID: "x", Source: "other"}); err == nil {
		t.Fatal("unknown source accepted")
	}
}

// deleteUserInTx runs DeleteUserRows in a transaction and reports how many of
// the user's rows the transaction itself sees afterwards, then ends it.
func deleteUserInTx(t *testing.T, s *Store, db *sql.DB, userID string, commit bool) int {
	t.Helper()

	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteUserRows(ctx, tx, userID); err != nil {
		t.Fatalf("DeleteUserRows: %v", err)
	}

	// The pool holds one connection and the tx owns it: read through the tx.
	var inTx int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM auth_tokens WHERE user_id = ?`, userID).Scan(&inTx); err != nil {
		t.Fatal(err)
	}

	end := tx.Rollback
	if commit {
		end = tx.Commit
	}

	if err := end(); err != nil {
		t.Fatal(err)
	}

	return inTx
}

func TestStore_DeleteUserRowsInCallerTx(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	for _, u := range []string{"u1", "u2"} {
		if err := s.CreateAccessTokenSession(ctx, "sig-"+u, newRequest("req-"+u, testClientA, u)); err != nil {
			t.Fatal(err)
		}
	}

	if n := deleteUserInTx(t, s, db, "u1", false); n != 0 {
		t.Fatalf("rows inside tx = %d, want 0", n)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u1'`); n != 1 {
		t.Fatalf("rows after rollback = %d, want 1", n)
	}

	deleteUserInTx(t, s, db, "u1", true)

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u1'`); n != 0 {
		t.Fatalf("u1 rows after commit = %d, want 0", n)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE user_id = 'u2'`); n != 1 {
		t.Fatalf("u2 rows = %d, want 1", n)
	}
}

func TestStore_DeleteExpiredRemovesPendingAppData(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := context.Background()
	rec := PendingRecord{Kind: "app-step", Data: []byte("state"), AppData: []byte("app secret")}

	if err := s.SavePending(ctx, "p1", rec, 10*time.Minute); err != nil {
		t.Fatalf("SavePending: %v", err)
	}

	if n, err := s.DeleteExpired(ctx, clock.t.Add(9*time.Minute)); err != nil || n != 0 {
		t.Fatalf("early DeleteExpired = %d, %v; want 0", n, err)
	}

	clock.t = clock.t.Add(10*time.Minute + time.Second)

	n, err := s.DeleteExpired(ctx, clock.t)
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpired = %d, %v; want 1", n, err)
	}

	if c := count(t, db, `SELECT count(*) FROM auth_pending WHERE app_data IS NOT NULL`); c != 0 {
		t.Fatalf("abandoned app data rows = %d, want 0", c)
	}

	if _, err := s.TakePending(ctx, "p1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TakePending after expiry = %v, want ErrNotFound", err)
	}
}

func TestStore_TakePendingOnce(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()
	want := PendingRecord{Kind: "k", Data: []byte("d"), AppData: []byte("a")}

	if err := s.SavePending(ctx, "p", want, time.Minute); err != nil {
		t.Fatal(err)
	}

	got, err := s.TakePending(ctx, "p")
	if err != nil || got.Kind != "k" || string(got.Data) != "d" || string(got.AppData) != "a" {
		t.Fatalf("TakePending = %+v, %v", got, err)
	}

	if _, err := s.TakePending(ctx, "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replay = %v, want ErrNotFound", err)
	}
}

func TestStore_RefreshRotationAndCodeReuse(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "r1", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	if err := s.RotateRefreshToken(ctx, "req-1", "r1"); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	for _, claim := range []struct{ requestID, signature string }{
		{requestID: "req-1", signature: "unknown"},
		{requestID: "req-other", signature: "r1"},
	} {
		if err := s.RotateRefreshToken(ctx, claim.requestID, claim.signature); !errors.Is(err, fosite.ErrSerializationFailure) {
			t.Fatalf("rotate %+v = %v, want ErrSerializationFailure", claim, err)
		}
	}

	if err := s.CreateAuthorizeCodeSession(ctx, "c1", newRequest("req-2", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	if err := s.InvalidateAuthorizeCodeSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}

	if err := s.InvalidateAuthorizeCodeSession(ctx, "c1"); !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
		t.Fatalf("second invalidate = %v", err)
	}

	if _, err := s.GetAuthorizeCodeSession(ctx, "c1", nil); !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
		t.Fatalf("get invalidated code = %v", err)
	}
}

// testFamily is the request id of the token family the refresh tests rotate.
const testFamily = "req-1"

// issuePair stores an access and a refresh token for req.
func issuePair(t *testing.T, s *Store, req fosite.Requester, access, refresh string) {
	t.Helper()

	if err := s.CreateAccessTokenSession(context.Background(), access, req); err != nil {
		t.Fatalf("CreateAccessTokenSession(%s): %v", access, err)
	}

	if err := s.CreateRefreshTokenSession(context.Background(), refresh, access, req); err != nil {
		t.Fatalf("CreateRefreshTokenSession(%s): %v", refresh, err)
	}
}

// refreshInTx runs the storage calls of fosite's refresh grant: the rotation
// of presented and the new pair, in the transaction fosite opens when the
// store offers one.
func refreshInTx(ctx context.Context, s *Store, req fosite.Requester, presented, access, refresh string) (err error) {
	ctx, err = storage.MaybeBeginTx(ctx, s)
	if err != nil {
		return err
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, storage.MaybeRollbackTx(ctx, s))
		}
	}()

	if err := s.RotateRefreshToken(ctx, req.GetID(), presented); err != nil {
		return err
	}

	if err := s.CreateAccessTokenSession(ctx, access, req); err != nil {
		return err
	}

	if err := s.CreateRefreshTokenSession(ctx, refresh, access, req); err != nil {
		return err
	}

	return storage.MaybeCommitTx(ctx, s)
}

// rotate refreshes the family with presented, as fosite does, and fails the test on any error.
func rotate(t *testing.T, s *Store, req fosite.Requester, presented, access, refresh string) {
	t.Helper()

	if err := refreshInTx(context.Background(), s, req, presented, access, refresh); err != nil {
		t.Fatalf("refresh with %s: %v", presented, err)
	}
}

// wantReuse asserts that refresh is a reuse: fosite reads it as inactive, and
// a rotation cannot claim it.
func wantReuse(t *testing.T, s *Store, refresh string) {
	t.Helper()

	ctx := context.Background()

	if _, err := s.GetRefreshTokenSession(ctx, refresh, nil); !errors.Is(err, fosite.ErrInactiveToken) {
		t.Fatalf("GetRefreshTokenSession(%s) = %v, want ErrInactiveToken", refresh, err)
	}

	if err := s.RotateRefreshToken(ctx, testFamily, refresh); !errors.Is(err, fosite.ErrSerializationFailure) {
		t.Fatalf("RotateRefreshToken(%s) = %v, want ErrSerializationFailure", refresh, err)
	}
}

// activeTokens lists the active tokens of the test family as kind:signature.
func activeTokens(t *testing.T, db *sql.DB) []string {
	t.Helper()

	rows, err := db.QueryContext(context.Background(),
		`SELECT kind || ':' || signature FROM auth_tokens WHERE request_id = ? AND active = 1 ORDER BY kind, signature`,
		testFamily)
	if err != nil {
		t.Fatalf("list active tokens: %v", err)
	}

	defer func() { _ = rows.Close() }()

	var out []string

	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			t.Fatalf("scan active token: %v", err)
		}

		out = append(out, token)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("list active tokens: %v", err)
	}

	return out
}

// TestStore_RefreshGraceWindow checks the grace window of a rotated refresh
// token: it works again until refreshReuseGrace after its first rotation, a
// retry does not extend that, and the window's end is exclusive.
func TestStore_RefreshGraceWindow(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := context.Background()
	req := newRequest(testFamily, testClientA, "u1")

	saveClient(t, s, testClientA)
	issuePair(t, s, req, "a0", "r0")
	rotate(t, s, req, "r0", "a1", "r1")

	clock.t = testNow.Add(refreshReuseGrace - time.Second)

	if _, err := s.GetRefreshTokenSession(ctx, "r0", nil); err != nil {
		t.Fatalf("GetRefreshTokenSession inside the window = %v, want the session", err)
	}

	rotate(t, s, req, "r0", "a2", "r2")

	if got, want := activeTokens(t, db), []string{"access:a2", "refresh:r2"}; !slices.Equal(got, want) {
		t.Fatalf("active tokens after the retry = %v, want %v", got, want)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE signature = 'r0' AND grace_until = ?`,
		testNow.Add(refreshReuseGrace).Unix()); n != 1 {
		t.Fatalf("r0 rows whose window ends %v after the first rotation = %d, want 1", refreshReuseGrace, n)
	}

	clock.t = testNow.Add(refreshReuseGrace)
	wantReuse(t, s, "r0")
}

// TestStore_RefreshFamilyTokenNotGraced checks that a refresh token revoked
// as another token of its family is never graced: neither one never
// presented, nor one presented earlier whose family has since moved on.
func TestStore_RefreshFamilyTokenNotGraced(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	req := newRequest(testFamily, testClientA, "u1")

	saveClient(t, s, testClientA)
	issuePair(t, s, req, "a0", "r0")
	rotate(t, s, req, "r0", "a1", "r1")

	clock.t = testNow.Add(time.Second)
	rotate(t, s, req, "r0", "a2", "r2")
	wantReuse(t, s, "r1")

	clock.t = testNow.Add(2 * time.Second)
	rotate(t, s, req, "r2", "a3", "r3")
	wantReuse(t, s, "r0")

	if got, want := activeTokens(t, db), []string{"access:a3", "refresh:r3"}; !slices.Equal(got, want) {
		t.Fatalf("active tokens = %v, want %v", got, want)
	}
}

// TestStore_RevokeClearsGrace checks that a revoked family never comes back
// through the grace window of its last rotated refresh token.
func TestStore_RevokeClearsGrace(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()
	req := newRequest(testFamily, testClientA, "u1")

	saveClient(t, s, testClientA)
	issuePair(t, s, req, "a0", "r0")
	rotate(t, s, req, "r0", "a1", "r1")

	if err := s.RevokeRefreshToken(ctx, testFamily); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	if err := s.RevokeAccessToken(ctx, testFamily); err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}

	wantReuse(t, s, "r0")

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE grace_until IS NOT NULL`); n != 0 {
		t.Fatalf("graced rows after revocation = %d, want 0", n)
	}

	if got := activeTokens(t, db); len(got) != 0 {
		t.Fatalf("active tokens after revocation = %v, want none", got)
	}
}

// TestStore_ConcurrentRotationLeavesOnePair runs fosite's refresh storage
// calls from many goroutines with one refresh token: each rotation and its
// new pair commit together, one after the other, so every refresh succeeds
// inside the grace window and exactly one pair stays active.
func TestStore_ConcurrentRotationLeavesOnePair(t *testing.T) {
	t.Parallel()

	// concurrentRotations is enough goroutines to make an unserialized race likely.
	const concurrentRotations = 16

	s, db, _ := openTestStore(t)
	ctx := context.Background()
	req := newRequest(testFamily, testClientA, "u1")

	saveClient(t, s, testClientA)
	issuePair(t, s, req, "a0", "r0")

	errs := make([]error, concurrentRotations)

	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = refreshInTx(ctx, s, req, "r0", fmt.Sprintf("a%d", i+1), fmt.Sprintf("r%d", i+1))
		})
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("refresh %d: %v", i+1, err)
		}
	}

	live := activeTokens(t, db)
	if len(live) != 2 || strings.TrimPrefix(live[0], "access:a") != strings.TrimPrefix(live[1], "refresh:r") {
		t.Fatalf("active tokens = %v, want the access and refresh token of one refresh", live)
	}
}

// TestStore_RotationRolledBackKeepsToken checks that the store opens the
// transaction fosite wraps a refresh in: when the new pair cannot be stored,
// the rolled-back rotation leaves the presented token and its family as they were.
func TestStore_RotationRolledBackKeepsToken(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	req := newRequest(testFamily, testClientA, "u1")

	saveClient(t, s, testClientA)
	issuePair(t, s, req, "a0", "r0")

	txs, ok := any(s).(storage.Transactional)
	if !ok {
		t.Fatal("Store does not implement storage.Transactional")
	}

	ctx, err := txs.BeginTX(context.Background())
	if err != nil {
		t.Fatalf("BeginTX: %v", err)
	}

	if _, err := txs.BeginTX(ctx); err == nil {
		t.Fatal("BeginTX inside a transaction succeeded, want a refusal")
	}

	if err := s.RotateRefreshToken(ctx, testFamily, "r0"); err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}

	if err := txs.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	if got, want := activeTokens(t, db), []string{"access:a0", "refresh:r0"}; !slices.Equal(got, want) {
		t.Fatalf("active tokens after rollback = %v, want %v", got, want)
	}

	if n := count(t, db, `SELECT count(*) FROM auth_tokens WHERE grace_until IS NOT NULL`); n != 0 {
		t.Fatalf("graced rows after rollback = %d, want 0", n)
	}
}

func TestStore_PurgeUnusedClientsKeepsLiveTokens(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	if err := s.CreateRefreshTokenSession(ctx, "r1", "", newRequest("req-1", testClientA, "u1")); err != nil {
		t.Fatal(err)
	}

	clock.t = clock.t.Add(2 * time.Hour)
	cutoff := clock.t.Add(-time.Hour)

	n, err := s.PurgeUnusedClients(ctx, cutoff, cutoff)
	if err != nil || n != 1 {
		t.Fatalf("PurgeUnusedClients = %d, %v; want 1", n, err)
	}

	if _, err := s.ClientByID(ctx, testClientB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unused client kept: %v", err)
	}
}

// TestStore_ClientHoldsTokens checks the lookup that tells a client whose
// document is refused while it holds tokens from an unknown one: an active
// token counts, a revoked one or another client's does not, and the lookup
// runs on an index, since unauthenticated requests reach it.
func TestStore_ClientHoldsTokens(t *testing.T) {
	t.Parallel()

	s, db, _ := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)

	if err := s.CreateRefreshTokenSession(ctx, "sig-a", "", newRequest("req-a", testClientA, "user-1")); err != nil {
		t.Fatalf("CreateRefreshTokenSession: %v", err)
	}

	for client, want := range map[string]bool{testClientA: true, testClientB: false} {
		if held, err := s.clientHoldsTokens(ctx, client); err != nil || held != want {
			t.Fatalf("clientHoldsTokens(%s) = %v, %v, want %v", client, held, err, want)
		}
	}

	if err := s.RevokeRefreshToken(ctx, "req-a"); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	if held, err := s.clientHoldsTokens(ctx, testClientA); err != nil || held {
		t.Fatalf("clientHoldsTokens after revocation = %v, %v, want false", held, err)
	}

	if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'auth_tokens_client_id'`); n != 1 {
		t.Fatalf("auth_tokens has %d client_id index, want 1", n)
	}
}

// openTxRefusalLog is part of the error record fositeStore leaves for a
// client or assertion statement refused inside the open token transaction.
const openTxRefusalLog = "inside the open token transaction refused"

// openTokenTx opens fosite's token transaction on a fresh store holding
// testClientA and its token pair, under a deadline: a statement that waits
// for the connection the transaction holds fails the test instead of
// hanging the suite. It returns the fosite storage, the transaction's
// context and the buffer its JSON logs go to.
func openTokenTx(t *testing.T) (*fositeStore, context.Context, *bytes.Buffer) {
	t.Helper()

	// lookupDeadline bounds a statement that waits for the held connection.
	const lookupDeadline = 5 * time.Second

	s, _, clock := openTestStore(t)
	saveClient(t, s, testClientA)
	issuePair(t, s, newRequest(testFamily, testClientA, "u1"), "a0", "r0")

	logs := new(bytes.Buffer)
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	f := &fositeStore{Store: s, clients: newClientResolver(s, nil, log, noopMetrics{}, clock.now), log: log}

	ctx, cancel := context.WithTimeout(t.Context(), lookupDeadline)
	t.Cleanup(cancel)

	txCtx, err := f.BeginTX(ctx)
	if err != nil {
		t.Fatalf("BeginTX: %v", err)
	}

	t.Cleanup(func() { _ = f.Rollback(txCtx) })

	return f, txCtx, logs
}

// wantOpenTxRefusalLogged fails unless logs hold the error record of a
// statement refused inside the open token transaction.
func wantOpenTxRefusalLogged(t *testing.T, logs *bytes.Buffer) {
	t.Helper()

	dec := json.NewDecoder(bytes.NewReader(logs.Bytes()))

	for dec.More() {
		var rec struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}

		if err := dec.Decode(&rec); err != nil {
			t.Fatalf("decode log record: %v", err)
		}

		if rec.Level == slog.LevelError.String() && strings.Contains(rec.Msg, openTxRefusalLog) {
			return
		}
	}

	t.Fatalf("logs = %s, want an error record of a statement refused inside the open token transaction", logs.String())
}

// TestStore_StatementsInOpenTxFailFast pins that each client, assertion and
// dashboard statement, which runs on the database, fails at once with
// errOutsideOpenTx when ctx carries fosite's transaction, instead of waiting
// for the one connection that transaction holds.
func TestStore_StatementsInOpenTxFailFast(t *testing.T) {
	t.Parallel()

	// assertionJTI is a client assertion id no store has seen.
	const assertionJTI = "jti-open-tx"

	for name, run := range map[string]func(s *Store, ctx context.Context) error{
		"ClientByID": func(s *Store, ctx context.Context) error {
			_, err := s.ClientByID(ctx, testClientA)

			return err
		},
		"SaveClient": func(s *Store, ctx context.Context) error {
			return s.SaveClient(ctx, &Client{
				ID: testClientB, Source: ClientSourceCIMD, Name: "c", RedirectURIs: []string{"https://x.example.com/cb"},
			})
		},
		"DeleteCachedDocument": func(s *Store, ctx context.Context) error {
			return s.DeleteCachedDocument(ctx, testClientA)
		},
		"clientHoldsTokens": func(s *Store, ctx context.Context) error {
			_, err := s.clientHoldsTokens(ctx, testClientA)

			return err
		},
		"ClientAssertionJWTValid": func(s *Store, ctx context.Context) error {
			return s.ClientAssertionJWTValid(WithAssertionClient(ctx, testClientA), assertionJTI)
		},
		"SetClientAssertionJWT": func(s *Store, ctx context.Context) error {
			return s.SetClientAssertionJWT(WithAssertionClient(ctx, testClientA), assertionJTI, testNow.Add(time.Minute))
		},
		"UserClients": func(s *Store, ctx context.Context) error {
			_, err := s.UserClients(ctx, "u1")

			return err
		},
		"RevokeUserClient": func(s *Store, ctx context.Context) error {
			return s.RevokeUserClient(ctx, "u1", testClientA)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, txCtx, _ := openTokenTx(t)

			if err := run(f.Store, txCtx); !errors.Is(err, errOutsideOpenTx) {
				t.Fatalf("%s = %v, want errOutsideOpenTx", name, err)
			}
		})
	}
}

// TestFositeStore_OpenTxRefusalLogged pins that each fosite storage entry
// point reaching a refused statement inside the open token transaction
// answers at once and logs the refusal at error.
func TestFositeStore_OpenTxRefusalLogged(t *testing.T) {
	t.Parallel()

	const (
		// assertionJTI is a client assertion id no store has seen.
		assertionJTI = "jti-open-tx"
		// dcrClientID is a registered (DCR) client id: not an https URL.
		dcrClientID = "dcr-client"
	)

	for name, run := range map[string]func(f *fositeStore, ctx context.Context) error{
		"token lookup": func(f *fositeStore, ctx context.Context) error {
			_, err := f.GetRefreshTokenSession(ctx, "r0", nil)

			return err
		},
		"GetClient, registered client": func(f *fositeStore, ctx context.Context) error {
			_, err := f.GetClient(ctx, dcrClientID)

			return err
		},
		"GetClient, CIMD client": func(f *fositeStore, ctx context.Context) error {
			_, err := f.GetClient(ctx, testClientA)

			return err
		},
		"SetClientAssertionJWT": func(f *fositeStore, ctx context.Context) error {
			return f.SetClientAssertionJWT(WithAssertionClient(ctx, testClientA), assertionJTI, testNow.Add(time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, txCtx, logs := openTokenTx(t)

			if err := run(f, txCtx); !errors.Is(err, errOutsideOpenTx) {
				t.Fatalf("%s = %v, want errOutsideOpenTx", name, err)
			}

			wantOpenTxRefusalLogged(t, logs)
		})
	}

	// The jti check is advisory: fosite would read any error from it as a
	// replay, so the refusal is logged and the check passes.
	t.Run("ClientAssertionJWTValid", func(t *testing.T) {
		t.Parallel()

		f, txCtx, logs := openTokenTx(t)

		if err := f.ClientAssertionJWTValid(WithAssertionClient(txCtx, testClientA), assertionJTI); err != nil {
			t.Fatalf("ClientAssertionJWTValid = %v, want nil", err)
		}

		wantOpenTxRefusalLogged(t, logs)
	})
}
