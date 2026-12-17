package mcpauth

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ory/fosite"
)

// endedLog records the (user, client) pairs a grant-ended hook received.
type endedLog struct {
	mu    sync.Mutex
	pairs []string
}

func (l *endedLog) hook(_ context.Context, userID, clientID string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.pairs = append(l.pairs, userID+"|"+clientID)
}

func (l *endedLog) sorted() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	out := slices.Clone(l.pairs)
	slices.Sort(out)

	return out
}

// newRequestRefreshUntil is newRequest with a refresh token that expires at
// refreshExp, so a test can keep one grant alive past another's expiry.
func newRequestRefreshUntil(reqID, clientID, subject string, refreshExp time.Time) *fosite.Request {
	r := newRequest(reqID, clientID, subject)
	r.GetSession().SetExpiresAt(fosite.RefreshToken, refreshExp)

	return r
}

// TestDeleteExpired_FiresGrantEndedOnlyWithoutLiveToken pins that the sweep
// reports a (user, client) pair once its last live token is gone, and only
// then: a pair that keeps a live token through another grant stays silent.
func TestDeleteExpired_FiresGrantEndedOnlyWithoutLiveToken(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	var log endedLog

	s.SetGrantEnded(log.hook)

	// u1 holds two grants of client A, the second living 24 hours longer.
	storeToken(t, s, kindAccess, "a1-a", newRequest("req-a1", testClientA, "u1"))
	storeToken(t, s, kindRefresh, "a1-r", newRequest("req-a1", testClientA, "u1"))
	storeToken(t, s, kindRefresh, "a2-r", newRequestRefreshUntil("req-a2", testClientA, "u1", testNow.Add(48*time.Hour)))
	// u1 on client B and u2 on client A hold one grant each.
	storeToken(t, s, kindRefresh, "b1-r", newRequest("req-b1", testClientB, "u1"))
	storeToken(t, s, kindRefresh, "a3-r", newRequest("req-a3", testClientA, "u2"))

	// Access tokens are gone, every refresh token lives: nothing ended.
	clock.t = testNow.Add(2 * time.Hour)

	if _, err := s.DeleteExpired(ctx, clock.t); err != nil {
		t.Fatalf("DeleteExpired (2h): %v", err)
	}

	if got := log.sorted(); len(got) != 0 {
		t.Fatalf("grant ended after 2h = %v, want none", got)
	}

	// 25 hours: the 24 hour refresh tokens are gone, req-a2 keeps (u1, A) alive.
	clock.t = testNow.Add(25 * time.Hour)

	if _, err := s.DeleteExpired(ctx, clock.t); err != nil {
		t.Fatalf("DeleteExpired (25h): %v", err)
	}

	want := []string{"u1|" + testClientB, "u2|" + testClientA}
	if got := log.sorted(); !slices.Equal(got, want) {
		t.Fatalf("grant ended after 25h = %v, want %v", got, want)
	}

	// 49 hours: the last grant of (u1, A) is gone.
	clock.t = testNow.Add(49 * time.Hour)

	if _, err := s.DeleteExpired(ctx, clock.t); err != nil {
		t.Fatalf("DeleteExpired (49h): %v", err)
	}

	want = append(want, "u1|"+testClientA)
	slices.Sort(want)

	if got := log.sorted(); !slices.Equal(got, want) {
		t.Fatalf("grant ended after 49h = %v, want %v", got, want)
	}
}

// TestDeleteExpired_NoHookIsNotAnError pins that a store with no hook sweeps
// as before.
func TestDeleteExpired_NoHookIsNotAnError(t *testing.T) {
	t.Parallel()

	s, _, clock := openTestStore(t)

	saveClient(t, s, testClientA)
	storeToken(t, s, kindRefresh, "r", newRequest("req-a", testClientA, "u1"))

	clock.t = testNow.Add(25 * time.Hour)

	if n, err := s.DeleteExpired(context.Background(), clock.t); err != nil || n != 1 {
		t.Fatalf("DeleteExpired = %d, %v, want 1, nil", n, err)
	}
}

// TestRevocation_FiresGrantEndedAfterTheLastGrantEnds pins the revoke path:
// the pairs a revocation deactivates are collected while it runs and reported
// by fireEnded, once, and only when the client holds no other live grant.
func TestRevocation_FiresGrantEndedAfterTheLastGrantEnds(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	var log endedLog

	s.SetGrantEnded(log.hook)

	storeToken(t, s, kindAccess, "a1-a", newRequest("req-a1", testClientA, "u1"))
	storeToken(t, s, kindRefresh, "a1-r", newRequest("req-a1", testClientA, "u1"))
	// A second live grant of the same pair.
	storeToken(t, s, kindRefresh, "a2-r", newRequest("req-a2", testClientA, "u1"))
	// Another client of the same user.
	storeToken(t, s, kindRefresh, "b1-r", newRequest("req-b1", testClientB, "u1"))

	revoke := func(reqID string) {
		t.Helper()

		ctx, ended := withEndedGrants(context.Background())

		if err := s.RevokeRefreshToken(ctx, reqID); err != nil {
			t.Fatalf("RevokeRefreshToken(%s): %v", reqID, err)
		}

		if err := s.RevokeAccessToken(ctx, reqID); err != nil {
			t.Fatalf("RevokeAccessToken(%s): %v", reqID, err)
		}

		s.fireEnded(ctx, ended)
	}

	// req-a2 stays live: (u1, A) has not ended.
	revoke("req-a1")

	if got := log.sorted(); len(got) != 0 {
		t.Fatalf("grant ended with a live grant left = %v, want none", got)
	}

	revoke("req-a2")

	if got, want := log.sorted(), []string{"u1|" + testClientA}; !slices.Equal(got, want) {
		t.Fatalf("grant ended = %v, want %v", got, want)
	}

	// Revoking again changes nothing and reports nothing new twice over: the
	// pair is still without a live token, so the hook is called again, which
	// the app must absorb (it is idempotent).
	revoke("req-a2")

	if got := len(log.sorted()); got != 2 {
		t.Fatalf("hook calls after repeated revoke = %d, want 2", got)
	}
}

// TestRevocation_WithoutCollectorCollectsNothing pins that the fosite entry
// points outside a collecting request (a dashboard revoke, a test) stay
// silent.
func TestRevocation_WithoutCollectorCollectsNothing(t *testing.T) {
	t.Parallel()

	s, _, _ := openTestStore(t)
	saveClient(t, s, testClientA)

	var log endedLog

	s.SetGrantEnded(log.hook)

	storeToken(t, s, kindRefresh, "r", newRequest("req-a", testClientA, "u1"))

	if err := s.RevokeRefreshToken(context.Background(), "req-a"); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	s.fireEnded(context.Background(), nil)

	if got := log.sorted(); len(got) != 0 {
		t.Fatalf("grant ended without collector = %v, want none", got)
	}
}

// TestPending_ClientID pins that an MCP sign-in names the client of its
// authorization request, and the app's own kinds name none.
func TestPending_ClientID(t *testing.T) {
	t.Parallel()

	mcp := &Pending{Kind: KindMCP, form: map[string][]string{"client_id": {testClientA}}}
	if got := mcp.ClientID(); got != testClientA {
		t.Fatalf("ClientID = %q, want %q", got, testClientA)
	}

	if got := (&Pending{Kind: "own"}).ClientID(); got != "" {
		t.Fatalf("ClientID of an app kind = %q, want empty", got)
	}

	if got := (&Pending{Kind: KindMCP}).ClientID(); got != "" {
		t.Fatalf("ClientID without a form = %q, want empty", got)
	}
}
