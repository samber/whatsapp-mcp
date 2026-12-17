package mcpauth

import (
	"context"
	"testing"
	"time"

	"github.com/ory/fosite"
)

// TestHoldsLiveTokenTx pins the in-transaction check an app runs before it
// deletes a user: another client's live access or refresh token counts; the
// excepted client's own, a revoked, an expired and another user's do not.
func TestHoldsLiveTokenTx(t *testing.T) {
	t.Parallel()

	s, db, clock := openTestStore(t)
	ctx := context.Background()

	saveClient(t, s, testClientA)
	saveClient(t, s, testClientB)

	holds := func(user, except string) bool {
		t.Helper()

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}

		defer func() { _ = tx.Rollback() }()

		got, err := s.HoldsLiveTokenTx(ctx, tx, user, except)
		if err != nil {
			t.Fatalf("HoldsLiveTokenTx(%s, %s): %v", user, except, err)
		}

		return got
	}

	// Only the excepted client's own token.
	storeToken(t, s, kindRefresh, "a1", newRequest("req-a1", testClientA, "u1"))

	if holds("u1", testClientA) {
		t.Fatal("own token counted")
	}

	if !holds("u1", testClientB) {
		t.Fatal("client A's live token not counted for B")
	}

	// Another user's token of the other client changes nothing for u1.
	storeToken(t, s, kindRefresh, "b-u2", newRequest("req-b2", testClientB, "u2"))

	if holds("u1", testClientA) {
		t.Fatal("another user's token counted")
	}

	// A revoked token of the other client does not count.
	storeToken(t, s, kindRefresh, "b1", newRequest("req-b1", testClientB, "u1"))

	if err := s.RevokeRefreshToken(ctx, "req-b1"); err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}

	if holds("u1", testClientA) {
		t.Fatal("revoked token counted")
	}

	// An expired token of the other client does not count.
	clock.t = testNow.Add(25 * time.Hour)

	expired := newRequest("req-b3", testClientB, "u1")
	expired.Session.SetExpiresAt(fosite.AccessToken, clock.t.Add(-time.Second))
	storeToken(t, s, kindAccess, "b-exp", expired)

	if holds("u1", testClientA) {
		t.Fatal("expired token counted")
	}
}
