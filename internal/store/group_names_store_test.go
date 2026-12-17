package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// groupOf builds a test group n with a name and a member count.
func groupOf(n int, name string, members int) GroupName {
	return GroupName{GroupJID: groupJIDOf(n), Name: name, Members: members}
}

func mustReplaceGroups(t *testing.T, s *Store, userID string, gs ...GroupName) {
	t.Helper()

	if err := s.ReplaceGroupNames(context.Background(), userID, gs); err != nil {
		t.Fatalf("ReplaceGroupNames: %v", err)
	}
}

func mustGroups(t *testing.T, s *Store, userID string) []GroupName {
	t.Helper()

	gs, err := s.GroupNames(context.Background(), userID)
	if err != nil {
		t.Fatalf("GroupNames: %v", err)
	}

	return gs
}

func TestReplaceGroupNames_WritesAndListsByName(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustReplaceGroups(t, s, u.ID, groupOf(1, "zeta", 3), groupOf(2, "Alpha", 43), groupOf(3, "beta", 0))

	want := []GroupName{groupOf(2, "Alpha", 43), groupOf(3, "beta", 0), groupOf(1, "zeta", 3)}
	if got := mustGroups(t, s, u.ID); !slices.Equal(got, want) {
		t.Errorf("GroupNames = %v, want %v (case-insensitive name order)", got, want)
	}
}

// TestReplaceGroupNames_DropsLeftGroupsAndUpdatesTheRest: a refresh is the
// whole truth: a group missing from it is a group the user left.
func TestReplaceGroupNames_DropsLeftGroupsAndUpdatesTheRest(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustReplaceGroups(t, s, u.ID, groupOf(1, "kept", 3), groupOf(2, "left", 5), groupOf(3, "renamed", 7))
	mustReplaceGroups(t, s, u.ID, groupOf(1, "kept", 4), groupOf(3, "new name", 7))

	want := []GroupName{groupOf(1, "kept", 4), groupOf(3, "new name", 7)}
	if got := mustGroups(t, s, u.ID); !slices.Equal(got, want) {
		t.Errorf("GroupNames = %v, want %v", got, want)
	}
}

// TestReplaceGroupNames_QuoteInJIDIsData: the ids of the kept groups travel as
// one JSON parameter, so no character of an id can change the statement.
func TestReplaceGroupNames_QuoteInJIDIsData(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	odd := GroupName{GroupJID: `1"2',3]@g.us`, Name: "odd", Members: 2}

	mustReplaceGroups(t, s, u.ID, odd, groupOf(1, "other", 3))
	mustReplaceGroups(t, s, u.ID, odd)

	if got, want := mustGroups(t, s, u.ID), []GroupName{odd}; !slices.Equal(got, want) {
		t.Errorf("GroupNames = %v, want %v", got, want)
	}
}

func TestReplaceGroupNames_EmptyListRemovesEveryGroup(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	mustReplaceGroups(t, s, u.ID, groupOf(1, "a", 1), groupOf(2, "b", 2))
	mustReplaceGroups(t, s, u.ID)

	if got := mustGroups(t, s, u.ID); len(got) != 0 {
		t.Errorf("GroupNames = %v, want none", got)
	}
}

func TestReplaceGroupNames_OtherUsersUntouched(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	a := newAnchorUser(t, s, "1001")
	b := newAnchorUser(t, s, "1002")

	mustReplaceGroups(t, s, a.ID, groupOf(1, "a", 1))
	mustReplaceGroups(t, s, b.ID, groupOf(1, "b", 2))
	mustReplaceGroups(t, s, a.ID)

	if got, want := mustGroups(t, s, b.ID), []GroupName{groupOf(1, "b", 2)}; !slices.Equal(got, want) {
		t.Errorf("other user's groups = %v, want %v", got, want)
	}
}

// TestReplaceGroupNames_UnchangedRowIsNotRewritten: a refresh every few
// minutes must not rewrite every row; updated_at moves only with the data.
func TestReplaceGroupNames_UnchangedRowIsNotRewritten(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	first := time.Unix(1_900_000_000, 0)
	s.now = func() time.Time { return first }

	mustReplaceGroups(t, s, u.ID, groupOf(1, "same", 3), groupOf(2, "changes", 3))

	s.now = func() time.Time { return first.Add(time.Hour) }

	mustReplaceGroups(t, s, u.ID, groupOf(1, "same", 3), groupOf(2, "changes", 4))

	updated := func(n int) int64 {
		var ts int64
		if err := s.db.QueryRowContext(ctx,
			`SELECT updated_at FROM group_names WHERE user_id = ? AND group_jid = ?`, u.ID, groupJIDOf(n)).Scan(&ts); err != nil {
			t.Fatalf("updated_at: %v", err)
		}

		return ts
	}

	if got := updated(1); got != first.Unix() {
		t.Errorf("unchanged row updated_at = %d, want %d (not rewritten)", got, first.Unix())
	}

	if got := updated(2); got != first.Add(time.Hour).Unix() {
		t.Errorf("changed row updated_at = %d, want %d", got, first.Add(time.Hour).Unix())
	}
}

// TestReplaceGroupNames_InvalidGroupRefusesTheWholeCall: nothing is written
// and nothing is dropped, so a bad entry never wipes the stored groups.
func TestReplaceGroupNames_InvalidGroupRefusesTheWholeCall(t *testing.T) {
	t.Parallel()

	cases := map[string]GroupName{
		"empty jid":      {GroupJID: "", Name: "x", Members: 1},
		"blank jid":      {GroupJID: "  ", Name: "x", Members: 1},
		"not a group":    {GroupJID: "16666660001@s.whatsapp.net", Name: "x", Members: 1},
		"negative count": {GroupJID: groupJIDOf(9), Name: "x", Members: -1},
	}

	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := openTemp(t)
			u := newAnchorUser(t, s, "1001")

			mustReplaceGroups(t, s, u.ID, groupOf(1, "stored", 3))

			if err := s.ReplaceGroupNames(context.Background(), u.ID, []GroupName{groupOf(2, "ok", 1), bad}); err == nil {
				t.Fatalf("ReplaceGroupNames(%+v) = nil, want an error", bad)
			}

			if got, want := mustGroups(t, s, u.ID), []GroupName{groupOf(1, "stored", 3)}; !slices.Equal(got, want) {
				t.Errorf("GroupNames after a refused call = %v, want %v", got, want)
			}
		})
	}
}

// TestReplaceGroupNames_UnknownUserWritesNothing: a refresh that finishes
// after the user was deleted must not bring their data back.
func TestReplaceGroupNames_UnknownUserWritesNothing(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	if err := s.ReplaceGroupNames(context.Background(), "no-such-user", []GroupName{groupOf(1, "a", 1)}); err != nil {
		t.Fatalf("ReplaceGroupNames: %v", err)
	}

	if got := mustGroups(t, s, "no-such-user"); len(got) != 0 {
		t.Errorf("GroupNames = %v, want none for an unknown user", got)
	}
}

func TestReplaceGroupNames_KeepsTheFirstMaxGroups(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	gs := make([]GroupName, 0, MaxGroupNamesPerUser+5)
	for i := range MaxGroupNamesPerUser + 5 {
		gs = append(gs, groupOf(i, fmt.Sprintf("g%04d", i), 2))
	}

	mustReplaceGroups(t, s, u.ID, gs...)

	got := mustGroups(t, s, u.ID)
	if len(got) != MaxGroupNamesPerUser {
		t.Fatalf("stored groups = %d, want %d", len(got), MaxGroupNamesPerUser)
	}

	if last := got[len(got)-1].Name; last != fmt.Sprintf("g%04d", MaxGroupNamesPerUser-1) {
		t.Errorf("last stored name = %q: the groups after the cap must be the ones dropped", last)
	}
}

// TestReplaceGroupNames_LongNameCutOnARuneBoundary: the stored name is valid
// UTF-8 whatever the cut falls on.
func TestReplaceGroupNames_LongNameCutOnARuneBoundary(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	// "é" takes two bytes, so with an even cap the cut falls on a boundary and
	// with a "x" in front it falls inside a rune.
	name := "x" + strings.Repeat("é", MaxGroupNameBytes)
	mustReplaceGroups(t, s, u.ID, groupOf(1, name, 2))

	got := mustGroups(t, s, u.ID)[0].Name
	if len(got) > MaxGroupNameBytes {
		t.Errorf("stored name = %d bytes, want at most %d", len(got), MaxGroupNameBytes)
	}

	if !utf8.ValidString(got) {
		t.Errorf("stored name is not valid UTF-8")
	}

	if got == "" || !strings.HasPrefix(name, got) {
		t.Errorf("stored name is not a non-empty prefix of the original")
	}
}

func TestReplaceGroupNames_NameKeptVerbatim(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	// Untrusted text: stored as given, only bounded.
	const name = "Gen AI — Builders 🚀 ' \" ; DROP TABLE users;"

	mustReplaceGroups(t, s, u.ID, groupOf(1, name, 43))

	if got := mustGroups(t, s, u.ID)[0].Name; got != name {
		t.Errorf("stored name = %q, want %q", got, name)
	}
}
