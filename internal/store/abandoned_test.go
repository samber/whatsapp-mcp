package store

import (
	"context"
	"testing"
	"time"
)

const abandonedGrace = 15 * time.Minute

// insertLiveToken gives userID a refresh token of client that the auth store
// reads as live: it expires in an hour of the real clock.
func insertLiveToken(t *testing.T, s *Store, userID, client, sig string) {
	t.Helper()

	_, err := s.db.ExecContext(context.Background(), `INSERT INTO auth_tokens
		(signature, kind, request_id, user_id, client_id, data, expires_at, created_at)
		VALUES (?, 'refresh', ?, ?, ?, x'00', ?, ?)`,
		sig, "req-"+sig, userID, client, time.Now().Add(time.Hour).Unix(), time.Now().Unix())
	if err != nil {
		t.Fatalf("insert token: %v", err)
	}
}

func userExists(t *testing.T, s *Store, userID string) bool {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM users WHERE id = ?`, userID).Scan(&n); err != nil {
		t.Fatalf("count users: %v", err)
	}

	return n == 1
}

// abandonedFixture is a user with a linked device, paired by the Claude client
// at the fixed clock now.
func abandonedFixture(t *testing.T, suffix string) (s *Store, userID string, now *time.Time) {
	t.Helper()

	s = openTestStore(t)
	clock := time.Unix(1_900_000_000, 0)
	s.now = func() time.Time { return clock }

	u, err := s.UpsertUser(context.Background(), jid(suffix))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if _, err := s.SetDevice(context.Background(), u.ID, "device-"+suffix); err != nil {
		t.Fatalf("SetDevice: %v", err)
	}

	if err := s.SetScopes(context.Background(), u.ID, testClientClaude, []string{ScopeRead}); err != nil {
		t.Fatalf("SetScopes: %v", err)
	}

	return s, u.ID, &clock
}

// TestDeleteUserIfAbandoned_LiveTokenOfAnotherClientKeepsTheUser: another
// client with a live token holds the user, whatever its pairing row says.
func TestDeleteUserIfAbandoned_LiveTokenOfAnotherClientKeepsTheUser(t *testing.T) {
	t.Parallel()

	s, userID, _ := abandonedFixture(t, "1")
	insertLiveToken(t, s, userID, testClientChatGPT, "chatgpt")

	deleted, _, err := s.DeleteUserIfAbandoned(context.Background(), userID, testClientClaude, abandonedGrace)
	if err != nil || deleted || !userExists(t, s, userID) {
		t.Fatalf("with another live token: deleted = %v, %v; user exists = %v; want kept", deleted, err, userExists(t, s, userID))
	}
}

// TestDeleteUserIfAbandoned_RecentPairingKeepsTheUser: a client paired less
// than the grace ago, with no token yet, holds the user; at exactly the grace
// it no longer does, and the user and every row of it go with the device JID
// for the caller to log out.
func TestDeleteUserIfAbandoned_RecentPairingKeepsTheUser(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s, userID, now := abandonedFixture(t, "2")

	if err := s.SetScopes(ctx, userID, testClientChatGPT, []string{ScopeRead}); err != nil {
		t.Fatalf("SetScopes: %v", err)
	}

	if deleted, _, err := s.DeleteUserIfAbandoned(ctx, userID, testClientClaude, abandonedGrace); err != nil || deleted {
		t.Fatalf("inside the grace: deleted = %v, %v; want kept", deleted, err)
	}

	*now = now.Add(abandonedGrace)

	deleted, device, err := s.DeleteUserIfAbandoned(ctx, userID, testClientClaude, abandonedGrace)
	if err != nil || !deleted || device != "device-2" {
		t.Fatalf("at the grace boundary: deleted = %v, device = %q, %v; want deleted with device-2", deleted, device, err)
	}

	if userExists(t, s, userID) {
		t.Fatal("user still exists after DeleteUserIfAbandoned")
	}

	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM user_clients WHERE user_id = ?`, userID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("user_clients rows left = %d, %v; want 0", rows, err)
	}
}

// TestDeleteUserIfAbandoned_AloneIsDeleted: a user whose only client ends is
// deleted at once, with no wait for the grace, its own tokens included.
func TestDeleteUserIfAbandoned_AloneIsDeleted(t *testing.T) {
	t.Parallel()

	s, userID, _ := abandonedFixture(t, "3")
	insertLiveToken(t, s, userID, testClientClaude, "own")

	deleted, _, err := s.DeleteUserIfAbandoned(context.Background(), userID, testClientClaude, abandonedGrace)
	if err != nil || !deleted {
		t.Fatalf("alone: deleted = %v, %v; want deleted", deleted, err)
	}
}

// TestDeleteUserIfAbandoned_UnknownUserIsNotAnError: an already deleted user
// (two clients ended at once) deletes nothing.
func TestDeleteUserIfAbandoned_UnknownUserIsNotAnError(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)

	deleted, device, err := s.DeleteUserIfAbandoned(context.Background(), "nobody", testClientClaude, abandonedGrace)
	if err != nil || deleted || device != "" {
		t.Fatalf("unknown user: deleted = %v, device = %q, %v; want nothing", deleted, device, err)
	}
}
