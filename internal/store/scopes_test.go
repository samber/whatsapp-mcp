package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()

	return openAt(t, filepath.Join(t.TempDir(), "s.db"), testKeyA)
}

// TestScopes_NewUserHasNone: a user created by pairing allows nothing, not
// even reading, until the choice page saves scopes.
func TestScopes_NewUserHasNone(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, err := s.UpsertUser(ctx, jid("1"))
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	got, err := s.Scopes(ctx, u.ID)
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
		if err := s.SetScopes(ctx, u.ID, c.in); err != nil {
			t.Fatalf("SetScopes(%v): %v", c.in, err)
		}

		if got, err := s.Scopes(ctx, u.ID); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("after SetScopes(%v): Scopes = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
}

// TestScopes_RepairKeepsChoice: pairing the same account again does not reset
// the stored scopes.
func TestScopes_RepairKeepsChoice(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("3"))
	if err := s.SetScopes(ctx, u.ID, []string{ScopeRead}); err != nil {
		t.Fatalf("SetScopes: %v", err)
	}

	if _, err := s.UpsertUser(ctx, jid("3")); err != nil {
		t.Fatalf("UpsertUser again: %v", err)
	}

	if got, _ := s.Scopes(ctx, u.ID); !slices.Equal(got, []string{ScopeRead}) {
		t.Fatalf("scopes after re-pair = %v, want [read]", got)
	}
}

func TestScopes_Refusals(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := context.Background()

	u, _ := s.UpsertUser(ctx, jid("4"))

	for _, bad := range [][]string{{"admin"}, {ScopeRead, ""}, {"READ"}, {"read write"}} {
		if err := s.SetScopes(ctx, u.ID, bad); !errors.Is(err, ErrUnknownScope) {
			t.Errorf("SetScopes(%q) = %v, want ErrUnknownScope", bad, err)
		}
	}

	if err := s.SetScopes(ctx, "nobody", []string{ScopeRead}); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetScopes unknown user = %v, want ErrNotFound", err)
	}

	for _, id := range []string{"nobody", ""} {
		if _, err := s.Scopes(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Scopes(%q) = %v, want ErrNotFound", id, err)
		}
	}
}
