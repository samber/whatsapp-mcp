package store

import (
	"context"
	"testing"
)

// tokenCount counts every token row of (userID, client), live or not.
func tokenCount(t *testing.T, s *Store, userID, client string) int {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM auth_tokens WHERE user_id = ? AND client_id = ?`, userID, client).Scan(&n); err != nil {
		t.Fatalf("count tokens: %v", err)
	}

	return n
}

// wantScopes wants n scopes saved for (userID, client).
func wantScopes(t *testing.T, s *Store, userID, client string, n int) {
	t.Helper()

	if sc, err := s.Scopes(context.Background(), userID, client); err != nil || len(sc) != n {
		t.Errorf("scopes of %s = %v, %v; want %d", client, sc, err, n)
	}
}

// TestEndOtherClients: every client but the excepted one loses its scope row
// and its tokens, a client with tokens and no scope row included; the excepted
// client, another user and the user row stay.
func TestEndOtherClients(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, userID, _ := abandonedFixture(t, "1")

	const (
		clientNoScopeRow = "https://client.example.com/tokens-only"
		pairing          = testClientClaude
		scoped           = testClientChatGPT
	)

	if err := s.SetScopes(ctx, userID, scoped, []string{ScopeRead, ScopeWrite}); err != nil {
		t.Fatalf("SetScopes: %v", err)
	}

	insertLiveToken(t, s, userID, pairing, "pairing")
	insertLiveToken(t, s, userID, scoped, "scoped")
	insertLiveToken(t, s, userID, clientNoScopeRow, "tokens-only")

	other, err := s.UpsertUser(ctx, jid("2"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := s.SetScopes(ctx, other.ID, scoped, []string{ScopeRead}); err != nil {
		t.Fatalf("SetScopes other: %v", err)
	}

	insertLiveToken(t, s, other.ID, scoped, "other-user")

	n, err := s.EndOtherClients(ctx, userID, pairing)
	if err != nil || n != 2 {
		t.Fatalf("EndOtherClients = %d, %v; want 2 clients ended", n, err)
	}

	for _, c := range []string{scoped, clientNoScopeRow} {
		if got := tokenCount(t, s, userID, c); got != 0 {
			t.Errorf("tokens of %s left = %d, want 0", c, got)
		}
	}

	wantScopes(t, s, userID, scoped, 0)
	wantScopes(t, s, userID, pairing, 1)

	if got := tokenCount(t, s, userID, pairing); got != 1 {
		t.Errorf("tokens of the excepted client = %d, want 1", got)
	}

	if got := tokenCount(t, s, other.ID, scoped); got != 1 {
		t.Errorf("tokens of another user = %d, want 1", got)
	}

	if !userExists(t, s, userID) {
		t.Error("the user row went")
	}

	// Idempotent: a second run finds nothing to end.
	if n, err := s.EndOtherClients(ctx, userID, pairing); err != nil || n != 0 {
		t.Errorf("second EndOtherClients = %d, %v; want 0, nil", n, err)
	}
}
