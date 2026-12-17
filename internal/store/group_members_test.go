package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// memberOf builds test member n with a name and a number.
func memberOf(n int, name string) GroupMember {
	return GroupMember{
		MemberJID: fmt.Sprintf("1777777%04d@s.whatsapp.net", n),
		Name:      name,
		Number:    fmt.Sprintf("+1777777%04d", n),
	}
}

func mustReplaceMembers(t *testing.T, s *Store, userID, groupJID string, ms ...GroupMember) {
	t.Helper()

	if err := s.ReplaceGroupMembers(context.Background(), userID, groupJID, ms); err != nil {
		t.Fatalf("ReplaceGroupMembers: %v", err)
	}
}

func mustMembers(t *testing.T, s *Store, userID, groupJID string) []GroupMember {
	t.Helper()

	ms, err := s.GroupMembers(context.Background(), userID, groupJID)
	if err != nil {
		t.Fatalf("GroupMembers: %v", err)
	}

	return ms
}

func countGroupMembers(t *testing.T, s *Store, userID string) int {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM group_members WHERE user_id = ?`, userID).Scan(&n); err != nil {
		t.Fatalf("count group members: %v", err)
	}

	return n
}

func TestReplaceGroupMembers_ReplacesTheWholeGroup(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	g1, g2 := groupJIDOf(1), groupJIDOf(2)

	mustReplaceMembers(t, s, u.ID, g1, memberOf(1, "a"), memberOf(2, "b"), memberOf(3, "c"))
	mustReplaceMembers(t, s, u.ID, g2, memberOf(1, "other"))
	mustReplaceMembers(t, s, u.ID, g1, memberOf(2, "b2"))

	if got, want := mustMembers(t, s, u.ID, g1), []GroupMember{memberOf(2, "b2")}; !slices.Equal(got, want) {
		t.Errorf("GroupMembers = %v, want %v", got, want)
	}

	if got, want := mustMembers(t, s, u.ID, g2), []GroupMember{memberOf(1, "other")}; !slices.Equal(got, want) {
		t.Errorf("other group = %v, want %v (untouched)", got, want)
	}
}

func TestReplaceGroupMembers_UnchangedRowIsNotRewritten(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	g := groupJIDOf(1)

	first := time.Unix(1_900_000_000, 0)
	s.now = func() time.Time { return first }

	mustReplaceMembers(t, s, u.ID, g, memberOf(1, "same"), memberOf(2, "changes"))

	s.now = func() time.Time { return first.Add(time.Hour) }

	admin := memberOf(2, "changes")
	admin.Admin = true

	mustReplaceMembers(t, s, u.ID, g, memberOf(1, "same"), admin)

	updated := func(n int) int64 {
		var ts int64
		if err := s.db.QueryRowContext(ctx,
			`SELECT updated_at FROM group_members WHERE user_id = ? AND member_jid = ?`,
			u.ID, memberOf(n, "").MemberJID).Scan(&ts); err != nil {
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

func TestReplaceGroupMembers_DuplicateMemberJIDLastWins(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	g := groupJIDOf(1)

	mustReplaceMembers(t, s, u.ID, g, memberOf(1, "first"), memberOf(2, "x"), memberOf(1, "last"))

	want := []GroupMember{memberOf(1, "last"), memberOf(2, "x")}
	if got := mustMembers(t, s, u.ID, g); !slices.Equal(got, want) {
		t.Errorf("GroupMembers = %v, want %v", got, want)
	}
}

func TestReplaceGroupMembers_EmptyListRefused(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	g := groupJIDOf(1)

	mustReplaceMembers(t, s, u.ID, g, memberOf(1, "a"))

	err := s.ReplaceGroupMembers(context.Background(), u.ID, g, nil)
	if !errors.Is(err, ErrNoGroupMembers) {
		t.Fatalf("ReplaceGroupMembers(empty) = %v, want ErrNoGroupMembers", err)
	}

	if got, want := mustMembers(t, s, u.ID, g), []GroupMember{memberOf(1, "a")}; !slices.Equal(got, want) {
		t.Errorf("GroupMembers after refusal = %v, want %v", got, want)
	}
}

func TestReplaceGroupMembers_InvalidInputRefusesTheWholeCall(t *testing.T) {
	t.Parallel()

	blank := memberOf(8, "x")
	blank.MemberJID = "  "

	noPlus := memberOf(9, "x")
	noPlus.Number = "0612345678"

	letters := memberOf(9, "x")
	letters.Number = "+12ab"

	plusOnly := memberOf(9, "x")
	plusOnly.Number = "+"

	cases := map[string]struct {
		group  string
		member GroupMember
	}{
		"not a group":       {"16666660001@s.whatsapp.net", memberOf(7, "x")},
		"blank group":       {"", memberOf(7, "x")},
		"blank member jid":  {groupJIDOf(1), blank},
		"number no plus":    {groupJIDOf(1), noPlus},
		"number with alpha": {groupJIDOf(1), letters},
		"plus alone":        {groupJIDOf(1), plusOnly},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := openTemp(t)
			u := newAnchorUser(t, s, "1001")

			mustReplaceMembers(t, s, u.ID, groupJIDOf(1), memberOf(1, "stored"))

			if err := s.ReplaceGroupMembers(context.Background(), u.ID, tc.group,
				[]GroupMember{memberOf(2, "ok"), tc.member}); err == nil {
				t.Fatalf("ReplaceGroupMembers(%q, %+v) = nil, want an error", tc.group, tc.member)
			}

			if got, want := mustMembers(t, s, u.ID, groupJIDOf(1)), []GroupMember{memberOf(1, "stored")}; !slices.Equal(got, want) {
				t.Errorf("GroupMembers after a refused call = %v, want %v", got, want)
			}

			if n := countGroupMembers(t, s, u.ID); n != 1 {
				t.Errorf("rows after a refused call = %d, want 1", n)
			}
		})
	}
}

func TestReplaceGroupMembers_EmptyNumberAccepted(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	m := memberOf(1, "")
	m.Number = ""

	mustReplaceMembers(t, s, u.ID, groupJIDOf(1), m)

	if got := mustMembers(t, s, u.ID, groupJIDOf(1)); !slices.Equal(got, []GroupMember{m}) {
		t.Errorf("GroupMembers = %v, want %v", got, []GroupMember{m})
	}
}

func TestReplaceGroupMembers_MoreThanMaxPerGroupRefused(t *testing.T) {
	t.Parallel()

	build := func(n int) []GroupMember {
		ms := make([]GroupMember, 0, n)
		for i := range n {
			ms = append(ms, memberOf(i, "m"))
		}

		return ms
	}

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	g := groupJIDOf(1)

	if err := s.ReplaceGroupMembers(context.Background(), u.ID, g, build(MaxGroupMembersPerGroup+1)); err == nil {
		t.Fatalf("ReplaceGroupMembers(%d members) = nil, want an error", MaxGroupMembersPerGroup+1)
	}

	if n := countGroupMembers(t, s, u.ID); n != 0 {
		t.Errorf("rows after a refused call = %d, want 0", n)
	}

	// A repeated id is one member: the limit counts distinct ids.
	full := build(MaxGroupMembersPerGroup)
	mustReplaceMembers(t, s, u.ID, g, append(full, full[0])...)

	if n := countGroupMembers(t, s, u.ID); n != MaxGroupMembersPerGroup {
		t.Errorf("rows = %d, want %d", n, MaxGroupMembersPerGroup)
	}
}

// replaceMembersWithCap runs ReplaceGroupMembers with a chosen per-user row cap.
func replaceMembersWithCap(s *Store, userID, groupJID string, rowCap int, members ...GroupMember) error {
	unique, kept, err := prepareGroupMembers(groupJID, members)
	if err != nil {
		return err
	}

	return s.replaceGroupMembers(context.Background(), userID, groupJID, unique, kept, rowCap)
}

func TestReplaceGroupMembers_UserRowCapRefusesAndKeepsOthers(t *testing.T) {
	t.Parallel()

	const smallCap = 5

	mustReplace := func(s *Store, userID, groupJID string, ms ...GroupMember) {
		t.Helper()

		if err := replaceMembersWithCap(s, userID, groupJID, smallCap, ms...); err != nil {
			t.Fatalf("replace with cap: %v", err)
		}
	}

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	g1, g2 := groupJIDOf(1), groupJIDOf(2)

	mustReplace(s, u.ID, g1, memberOf(1, "a"), memberOf(2, "b"), memberOf(3, "c"))

	err := replaceMembersWithCap(s, u.ID, g2, smallCap, memberOf(1, "x"), memberOf(2, "y"), memberOf(3, "z"))
	if !errors.Is(err, ErrGroupMembersLimit) {
		t.Fatalf("ReplaceGroupMembers over the cap = %v, want ErrGroupMembersLimit", err)
	}

	if got := mustMembers(t, s, u.ID, g2); len(got) != 0 {
		t.Errorf("refused group rows = %v, want none", got)
	}

	if n := countGroupMembers(t, s, u.ID); n != 3 {
		t.Errorf("rows after refusal = %d, want 3 (others kept)", n)
	}

	// Exactly at the cap is accepted.
	mustReplace(s, u.ID, g2, memberOf(1, "x"), memberOf(2, "y"))

	// Replacing a stored group counts its new size, not old plus new.
	mustReplace(s, u.ID, g1, memberOf(1, "a"), memberOf(2, "b"), memberOf(3, "c"))

	if n := countGroupMembers(t, s, u.ID); n != smallCap {
		t.Errorf("rows = %d, want %d", n, smallCap)
	}
}

func TestReplaceGroupMembers_UnknownUserWritesNothing(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	if err := s.ReplaceGroupMembers(context.Background(), "no-such-user", groupJIDOf(1),
		[]GroupMember{memberOf(1, "a")}); err != nil {
		t.Fatalf("ReplaceGroupMembers: %v", err)
	}

	if n := countGroupMembers(t, s, "no-such-user"); n != 0 {
		t.Errorf("rows = %d, want none for an unknown user", n)
	}
}

func TestReplaceGroupMembers_LongNameCutOnARuneBoundary(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")

	name := "x" + strings.Repeat("é", MaxGroupMemberNameBytes)
	mustReplaceMembers(t, s, u.ID, groupJIDOf(1), memberOf(1, name))

	got := mustMembers(t, s, u.ID, groupJIDOf(1))[0].Name
	if len(got) > MaxGroupMemberNameBytes {
		t.Errorf("stored name = %d bytes, want at most %d", len(got), MaxGroupMemberNameBytes)
	}

	if !utf8.ValidString(got) {
		t.Errorf("stored name is not valid UTF-8")
	}

	if got == "" || !strings.HasPrefix(name, got) {
		t.Errorf("stored name is not a non-empty prefix of the original")
	}
}

func TestReplaceGroupNames_DropsMembersOfLeftGroups(t *testing.T) {
	t.Parallel()

	s := openTemp(t)
	u := newAnchorUser(t, s, "1001")
	other := newAnchorUser(t, s, "1002")

	mustReplaceGroups(t, s, u.ID, groupOf(1, "kept", 2), groupOf(2, "left", 2))
	mustReplaceMembers(t, s, u.ID, groupJIDOf(1), memberOf(1, "a"))
	mustReplaceMembers(t, s, u.ID, groupJIDOf(2), memberOf(1, "b"))
	mustReplaceMembers(t, s, other.ID, groupJIDOf(2), memberOf(1, "c"))

	mustReplaceGroups(t, s, u.ID, groupOf(1, "kept", 2))

	if got := mustMembers(t, s, u.ID, groupJIDOf(2)); len(got) != 0 {
		t.Errorf("members of a left group = %v, want none", got)
	}

	if got := mustMembers(t, s, u.ID, groupJIDOf(1)); len(got) != 1 {
		t.Errorf("members of a kept group = %v, want 1", got)
	}

	if got := mustMembers(t, s, other.ID, groupJIDOf(2)); len(got) != 1 {
		t.Errorf("other user's members = %v, want 1", got)
	}
}

func TestDeleteUser_DeletesGroupMembers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	s := openTemp(t)
	gone := newAnchorUser(t, s, "1001")
	keep := newAnchorUser(t, s, "1002")

	mustReplaceMembers(t, s, gone.ID, groupJIDOf(1), memberOf(1, "a"), memberOf(2, "b"))
	mustReplaceMembers(t, s, keep.ID, groupJIDOf(1), memberOf(1, "c"))

	if _, err := s.DeleteUser(ctx, gone.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}

	if n := countGroupMembers(t, s, gone.ID); n != 0 {
		t.Errorf("members of the deleted user = %d, want 0", n)
	}

	if n := countGroupMembers(t, s, keep.ID); n != 1 {
		t.Errorf("members of the other user = %d, want 1", n)
	}
}

func TestGroupMember_PrintsNothing(t *testing.T) {
	t.Parallel()

	m := GroupMember{MemberJID: "1555000111@s.whatsapp.net", Name: "Jane Secret", Number: "+1555000111", Admin: true}

	var logs bytes.Buffer

	slog.New(slog.NewTextHandler(&logs, nil)).Info("member", "m", m)

	outputs := map[string]string{
		"%v":   fmt.Sprintf("%v", m),
		"%+v":  fmt.Sprintf("%+v", m),
		"%#v":  fmt.Sprintf("%#v", m),
		"slog": logs.String(),
	}

	for verb, out := range outputs {
		for _, secret := range []string{"1555000111", "Jane", "Secret"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s output %q holds %q", verb, out, secret)
			}
		}

		if !strings.Contains(out, "[redacted]") {
			t.Errorf("%s output %q lacks [redacted]", verb, out)
		}
	}
}
