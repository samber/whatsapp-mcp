package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// MaxGroupNamesPerUser caps the groups kept per user. It equals
	// MaxAnchorsPerUser: a chat list never shows more chats than that.
	MaxGroupNamesPerUser = 500

	// MaxGroupNameBytes caps a stored group subject. WhatsApp limits a subject
	// to 100 characters, at most 4 bytes each; the cap keeps a hostile or buggy
	// value from growing the row.
	MaxGroupNameBytes = 400

	// groupJIDSuffix is the server part of every group id.
	groupJIDSuffix = "@g.us"
)

// GroupName is one joined group: its subject and how many participants it has.
// Name is untrusted third-party text. GroupJID and Name are personal data:
// never log them.
type GroupName struct {
	GroupJID string
	Name     string
	Members  int
}

// Validation messages name the field, never the value: values are ids.
var (
	errGroupJID     = errors.New("store: group name: id is not a group id")
	errGroupMembers = errors.New("store: group name: negative member count")
)

// Statements. The upsert writes only when the data changed, so a refresh every
// few minutes leaves unchanged rows (and their updated_at) alone. The delete
// takes the kept ids as one JSON array parameter: no id can change the
// statement, and the number of groups does not meet SQLite's limit on bound
// parameters.
const (
	upsertGroupNameSQL = `INSERT INTO group_names (user_id, group_jid, name, members, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, group_jid) DO UPDATE SET
    name = excluded.name, members = excluded.members, updated_at = excluded.updated_at
WHERE group_names.name <> excluded.name OR group_names.members <> excluded.members`
	deleteLeftGroupsSQL = `DELETE FROM group_names WHERE user_id = ?
AND group_jid NOT IN (SELECT value FROM json_each(?))`
	// deleteLeftGroupMembersSQL drops the members of the groups the user left,
	// in the same transaction as deleteLeftGroupsSQL.
	deleteLeftGroupMembersSQL = `DELETE FROM group_members WHERE user_id = ?
AND group_jid NOT IN (SELECT value FROM json_each(?))`
)

// Validate reports whether the group can be stored: a group id and a member
// count that is not negative. Errors name the field, never the value.
func (g GroupName) Validate() error {
	switch {
	case !isGroupID(g.GroupJID):
		return errGroupJID
	case g.Members < 0:
		return errGroupMembers
	}

	return nil
}

// ReplaceGroupNames makes the stored groups of a user equal to groups: it
// writes the new and the changed ones and deletes the ones missing, which are
// groups the user left. Call it only with the complete answer of a successful
// group list: a partial or failed list would delete groups still joined, and
// an empty list deletes them all. An invalid group refuses the whole call
// before anything is written. Names are cut to MaxGroupNameBytes on a rune
// boundary, and only the first MaxGroupNamesPerUser groups are kept. A user
// without a row (deleted meanwhile) gets nothing written, so a late refresh
// never resurrects data.
func (s *Store) ReplaceGroupNames(ctx context.Context, userID string, groups []GroupName) (err error) {
	if len(groups) > MaxGroupNamesPerUser {
		groups = groups[:MaxGroupNamesPerUser]
	}

	for _, g := range groups {
		if err := g.Validate(); err != nil {
			return err
		}
	}

	kept, err := json.Marshal(groupIDs(groups))
	if err != nil {
		return fmt.Errorf("store: replace group names: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: replace group names: begin: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()

	// The write lock is held since BEGIN (_txlock=immediate), so the user
	// cannot disappear between this check and the writes.
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, userID).Scan(&exists); err != nil {
		return fmt.Errorf("store: replace group names: %w", err)
	}

	if exists == 0 {
		return tx.Rollback()
	}

	updatedAt := s.now().Unix()

	for _, g := range groups {
		if _, err = tx.ExecContext(ctx, upsertGroupNameSQL,
			userID, g.GroupJID, truncateName(g.Name, MaxGroupNameBytes), g.Members, updatedAt); err != nil {
			return fmt.Errorf("store: replace group names: %w", err)
		}
	}

	if err = dropLeftGroups(ctx, tx, userID, string(kept)); err != nil {
		return err
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("store: replace group names: commit: %w", err)
	}

	return nil
}

// dropLeftGroups deletes the groups missing from kept (a JSON array of group
// ids) and their members, inside the caller's transaction.
func dropLeftGroups(ctx context.Context, tx *sql.Tx, userID, kept string) error {
	if _, err := tx.ExecContext(ctx, deleteLeftGroupsSQL, userID, kept); err != nil {
		return fmt.Errorf("store: replace group names: drop left groups: %w", err)
	}

	if _, err := tx.ExecContext(ctx, deleteLeftGroupMembersSQL, userID, kept); err != nil {
		return fmt.Errorf("store: replace group names: drop members of left groups: %w", err)
	}

	return nil
}

// GroupNames lists a user's stored groups by name, ignoring case, then by id.
func (s *Store) GroupNames(ctx context.Context, userID string) (groups []GroupName, err error) {
	// A literal statement with ? placeholders: no value is concatenated into the SQL.
	// bearer:disable go_gosec_sql_concat_sqli
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_jid, name, members FROM group_names WHERE user_id = ? ORDER BY name COLLATE NOCASE, group_jid`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: group names: %w", err)
	}

	defer func() { err = errors.Join(err, rows.Close()) }()

	for rows.Next() {
		g, scanErr := scanGroupName(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: group names: %w", scanErr)
		}

		groups = append(groups, g)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: group names: %w", err)
	}

	return groups, nil
}

// isGroupID reports whether jid is a non-blank user part followed by the group
// server.
func isGroupID(jid string) bool {
	user, ok := strings.CutSuffix(jid, groupJIDSuffix)

	return ok && strings.TrimSpace(user) != ""
}

func scanGroupName(row interface{ Scan(dest ...any) error }) (GroupName, error) {
	var g GroupName

	err := row.Scan(&g.GroupJID, &g.Name, &g.Members)

	return g, err
}

func groupIDs(groups []GroupName) []string {
	ids := make([]string, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, g.GroupJID)
	}

	return ids
}

// truncateName cuts s to at most limit bytes without splitting a rune.
func truncateName(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut]
}
