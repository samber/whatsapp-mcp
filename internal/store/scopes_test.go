package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

const (
	testClientClaude  = "https://claude.example.com/client.json"
	testClientChatGPT = "https://chatgpt.example.com/client.json"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()

	return openAt(t, filepath.Join(t.TempDir(), "s.db"), testKeyA)
}

// TestScopes_NewClientHasNone: a client that never paired allows nothing, not
// even reading, until the choice page saves scopes for it.
func TestScopes_NewClientHasNone(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, err := s.UpsertUser(ctx, jid("1"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	got, err := s.Scopes(ctx, u.ID, testClientClaude)
	if err != nil || len(got) != 0 {
		t.Fatalf("Scopes = %v, %v; want none, nil", got, err)
	}
}

func TestScopes_SetNormalizesAndReplaces(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, err := s.UpsertUser(ctx, jid("2"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	cases := []struct {
		in, want []string
	}{
		{[]string{ScopeWrite, ScopeRead, ScopeRead}, []string{ScopeRead, ScopeWrite}},
		{[]string{ScopeRead}, []string{ScopeRead}},
		{[]string{ScopeWrite}, []string{ScopeWrite}},
		{nil, nil},
		{[]string{}, nil},
	}
	for _, c := range cases {
		if err := s.SetScopes(ctx, u.ID, testClientClaude, c.in); err != nil {
			t.Fatalf("SetScopes(%v): %v", c.in, err)
		}

		if got, err := s.Scopes(ctx, u.ID, testClientClaude); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("after SetScopes(%v): Scopes = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
}

// TestScopes_PerClient: two clients of one user keep their own choice, and
// pairing one again never changes the other's.
func TestScopes_PerClient(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("3"))

	if err := s.SetScopes(ctx, u.ID, testClientClaude, []string{ScopeRead, ScopeWrite}); err != nil {
		t.Fatalf("SetScopes(claude): %v", err)
	}

	if err := s.SetScopes(ctx, u.ID, testClientChatGPT, []string{ScopeRead}); err != nil {
		t.Fatalf("SetScopes(chatgpt): %v", err)
	}

	for client, want := range map[string][]string{
		testClientClaude:  {ScopeRead, ScopeWrite},
		testClientChatGPT: {ScopeRead},
	} {
		if got, err := s.Scopes(ctx, u.ID, client); err != nil || !slices.Equal(got, want) {
			t.Fatalf("Scopes(%s) = %v, %v; want %v", client, got, err, want)
		}
	}

	// The same account pairing again keeps the user, and with it every choice.
	if _, err := s.UpsertUser(ctx, jid("3")); err != nil {
		t.Fatalf("UpsertUser again: %v", err)
	}

	if got, _ := s.Scopes(ctx, u.ID, testClientClaude); !slices.Equal(got, []string{ScopeRead, ScopeWrite}) {
		t.Fatalf("claude scopes after re-pair = %v, want [read write]", got)
	}

	// Another user's client of the same id is a different row.
	other, _ := s.UpsertUser(ctx, jid("4"))
	if got, err := s.Scopes(ctx, other.ID, testClientClaude); err != nil || len(got) != 0 {
		t.Fatalf("other user's scopes = %v, %v; want none", got, err)
	}
}

func TestScopes_Refusals(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("5"))

	for _, bad := range [][]string{{"admin"}, {ScopeRead, ""}, {"READ"}, {"read write"}} {
		if err := s.SetScopes(ctx, u.ID, testClientClaude, bad); !errors.Is(err, ErrUnknownScope) {
			t.Errorf("SetScopes(%q) = %v, want ErrUnknownScope", bad, err)
		}
	}

	if err := s.SetScopes(ctx, "nobody", testClientClaude, []string{ScopeRead}); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetScopes unknown user = %v, want ErrNotFound", err)
	}

	if err := s.SetScopes(ctx, u.ID, "", []string{ScopeRead}); !errors.Is(err, ErrEmptyClient) {
		t.Errorf("SetScopes empty client = %v, want ErrEmptyClient", err)
	}

	for _, id := range []string{"nobody", ""} {
		if _, err := s.Scopes(ctx, id, testClientClaude); !errors.Is(err, ErrNotFound) {
			t.Errorf("Scopes(%q) = %v, want ErrNotFound", id, err)
		}
	}

	// A token without a client id (never issued by the server) reads nothing.
	if got, err := s.Scopes(ctx, u.ID, ""); err != nil || len(got) != 0 {
		t.Errorf("Scopes empty client = %v, %v; want none, nil", got, err)
	}
}

// TestDeleteClientScopes: only the named client's row goes; deleting nothing
// is not an error.
func TestDeleteClientScopes(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("6"))
	_ = s.SetScopes(ctx, u.ID, testClientClaude, []string{ScopeRead})
	_ = s.SetScopes(ctx, u.ID, testClientChatGPT, []string{ScopeRead})

	for range 2 {
		if err := s.DeleteClientScopes(ctx, u.ID, testClientClaude); err != nil {
			t.Fatalf("DeleteClientScopes: %v", err)
		}
	}

	if got, _ := s.Scopes(ctx, u.ID, testClientClaude); len(got) != 0 {
		t.Fatalf("claude scopes after delete = %v, want none", got)
	}

	if got, _ := s.Scopes(ctx, u.ID, testClientChatGPT); !slices.Equal(got, []string{ScopeRead}) {
		t.Fatalf("chatgpt scopes after claude delete = %v, want [read]", got)
	}
}

// TestDeleteUser_RemovesClientScopes: no row of the user's clients survives
// the user.
func TestDeleteUser_RemovesClientScopes(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("8"))
	_ = s.SetScopes(ctx, u.ID, testClientClaude, []string{ScopeRead})

	if _, err := s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM user_clients WHERE user_id = ?`, u.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("user_clients rows after DeleteUser = %d, %v; want 0", n, err)
	}
}
