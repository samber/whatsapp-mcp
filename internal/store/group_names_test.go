package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// groupJIDOf is the fictional group JID of test group n.
func groupJIDOf(n int) string { return fmt.Sprintf("1666666%04d-1@g.us", n) }

// insertGroupName writes a row directly: the store API for this table comes
// in a later step, and the deletion rules must hold whatever writes the rows.
func insertGroupName(t *testing.T, s *Store, userID string, n int) {
	t.Helper()

	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO group_names (user_id, group_jid, name, members, updated_at) VALUES (?, ?, 'g', 3, ?)`,
		userID, groupJIDOf(n), anchorBaseTS)
	if err != nil {
		t.Fatalf("insert group name: %v", err)
	}
}

func countGroupNames(t *testing.T, s *Store, userID string) int {
	t.Helper()

	var n int
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM group_names WHERE user_id = ?`, userID).Scan(&n); err != nil {
		t.Fatalf("count group names: %v", err)
	}

	return n
}

// TestDeleteUser_DeletesGroupNames: unlink and session death (DeleteUser) and
// the inactivity purge (DeleteUserIfInactive) hard-delete the user's group
// names, and only theirs.
func TestDeleteUser_DeletesGroupNames(t *testing.T) {
	t.Parallel()

	deleteUser := func(ctx context.Context, s *Store, userID string) error {
		_, err := s.DeleteUser(ctx, userID)
		return err
	}
	purgeInactive := func(ctx context.Context, s *Store, userID string) error {
		ok, _, err := s.DeleteUserIfInactive(ctx, userID, s.now().Add(time.Hour))
		if err != nil || !ok {
			return fmt.Errorf("deleted %v, err %w", ok, err)
		}

		return nil
	}

	for _, tc := range []struct {
		name string
		del  func(ctx context.Context, s *Store, userID string) error
	}{{"unlink", deleteUser}, {"inactivity purge", purgeInactive}} {
		name, del := tc.name, tc.del
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			s := openTemp(t)
			gone := newAnchorUser(t, s, "1001")
			keep := newAnchorUser(t, s, "1002")

			insertGroupName(t, s, gone.ID, 1)
			insertGroupName(t, s, gone.ID, 2)
			insertGroupName(t, s, keep.ID, 1)

			if err := del(ctx, s, gone.ID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			if n := countGroupNames(t, s, gone.ID); n != 0 {
				t.Errorf("group names of the deleted user = %d, want 0", n)
			}

			if n := countGroupNames(t, s, keep.ID); n != 1 {
				t.Errorf("group names of the other user = %d, want 1", n)
			}
		})
	}
}

// TestGroupNamesTableColumns pins the columns: a name and a count are the only
// group data the table holds.
func TestGroupNamesTableColumns(t *testing.T) {
	t.Parallel()

	s := openTemp(t)

	rows, err := s.db.QueryContext(context.Background(), `SELECT name FROM pragma_table_info('group_names') ORDER BY cid`)
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("rows.Close: %v", err)
		}
	}()

	var got []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got = append(got, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	want := []string{"user_id", "group_jid", "name", "members", "updated_at"}
	if !slices.Equal(got, want) {
		t.Errorf("group_names columns = %v, want exactly %v", got, want)
	}
}
